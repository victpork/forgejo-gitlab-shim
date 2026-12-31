package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// The Nuxt Studio side: the two GitLab endpoints Studio calls, limited to the
// allowed branches and paths because Studio's token reaches every editor's browser.

// ---------- GitLab endpoint handlers ----------

func parseProject(rawID string) (owner, repo string, err error) {
	id, err := url.PathUnescape(rawID)
	if err != nil {
		return "", "", herr(404, "404 Project Not Found")
	}
	slash := strings.LastIndex(id, "/")
	if slash <= 0 {
		return "", "", herr(404, `404 Project Not Found (shim needs "owner/repo", not a numeric id)`)
	}
	owner, repo = id[:slash], id[slash+1:]
	if strings.Contains(owner, "/") {
		return "", "", herr(404, "404 Project Not Found (Forgejo has no nested groups)")
	}
	if len(cfg.allowedRepos) > 0 && !slices.Contains(cfg.allowedRepos, strings.ToLower(owner+"/"+repo)) {
		return "", "", herr(404, "404 Project Not Found")
	}
	return owner, repo, nil
}

type gitlabFile struct {
	FileName     string `json:"file_name"`
	FilePath     string `json:"file_path"`
	Size         int64  `json:"size"`
	Encoding     string `json:"encoding"`
	Content      string `json:"content"`
	Ref          string `json:"ref"`
	BlobID       string `json:"blob_id"`
	CommitID     string `json:"commit_id"`
	LastCommitID string `json:"last_commit_id"`
}

func handleGetFile(r *http.Request, rawID, rawPath string) (any, error) {
	auth, err := forgejoAuth(r)
	if err != nil {
		return nil, err
	}
	owner, repo, err := parseProject(rawID)
	if err != nil {
		return nil, err
	}
	path, err := url.PathUnescape(rawPath)
	if err != nil {
		return nil, herr(400, "invalid file path")
	}
	ref := r.URL.Query().Get("ref")
	f, err := getFile(r.Context(), auth, owner, repo, path, ref)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, herr(404, "404 File Not Found")
	}
	return gitlabFile{
		FileName:     f.Name,
		FilePath:     f.Path,
		Size:         f.Size,
		Encoding:     "base64",
		Content:      stripNewlines(f.Content),
		Ref:          ref,
		BlobID:       f.SHA,
		CommitID:     f.LastCommitSHA,
		LastCommitID: f.LastCommitSHA,
	}, nil
}

func stripNewlines(s string) string { return strings.ReplaceAll(s, "\n", "") }

func toBase64(content *string, encoding string) string {
	if content == nil {
		return ""
	}
	c := *content
	if encoding == "base64" {
		if i := strings.Index(c, ";base64,"); strings.HasPrefix(c, "data:") && i != -1 {
			return c[i+8:]
		}
		return c
	}
	return base64.StdEncoding.EncodeToString([]byte(c))
}

type gitlabAction struct {
	Action       string  `json:"action"`
	FilePath     string  `json:"file_path"`
	PreviousPath string  `json:"previous_path"`
	Content      *string `json:"content"`
	Encoding     string  `json:"encoding"`
}

type commitRequest struct {
	Branch        string         `json:"branch"`
	CommitMessage string         `json:"commit_message"`
	Actions       []gitlabAction `json:"actions"`
	AuthorName    string         `json:"author_name"`
	AuthorEmail   string         `json:"author_email"`
}

type fileOp struct {
	Operation string  `json:"operation"`
	Path      string  `json:"path"`
	FromPath  string  `json:"from_path,omitempty"`
	Content   *string `json:"content,omitempty"`
	SHA       string  `json:"sha,omitempty"`
}

type identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type commitPayload struct {
	Branch    string    `json:"branch"`
	Message   string    `json:"message"`
	Files     []fileOp  `json:"files"`
	Author    *identity `json:"author,omitempty"`
	Committer *identity `json:"committer"`
}

type gitlabCommit struct {
	ID          string `json:"id,omitempty"`
	ShortID     string `json:"short_id"`
	Title       string `json:"title"`
	Message     string `json:"message"`
	AuthorName  string `json:"author_name,omitempty"`
	AuthorEmail string `json:"author_email,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	WebURL      string `json:"web_url"`
}

// checkPath rejects anything that isn't a plain relative path: no "..", ".", empty
// segments, absolute paths, backslashes, control characters or .git directories.
// It checks the raw string, so there is nothing for a later normalisation step to reinterpret.
func checkPath(p string) error {
	if p == "" {
		return herr(400, "file_path is required")
	}
	if strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\\') {
		return herr(403, "path %q is not allowed: must be relative, with forward slashes", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return herr(403, "path %q is not allowed: control character", p)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return herr(403, "path %q is not allowed: segment %q", p, seg)
		}
	}
	return nil
}

// checkWritePath allows a commit to touch p only if it is a clean path inside an allowed directory.
func checkWritePath(p string) error {
	if err := checkPath(p); err != nil {
		return err
	}
	for _, prefix := range cfg.allowedPaths {
		if strings.HasPrefix(p, prefix) {
			return nil
		}
	}
	return herr(403, "path %q is not allowed: commits may only change files under %s", p, strings.Join(cfg.allowedPaths, ", "))
}

// checkCommit refuses the whole request before anything reaches Forgejo.
func checkCommit(body commitRequest) error {
	if !slices.Contains(cfg.allowedBranches, body.Branch) {
		return herr(403, "branch %q is not allowed", body.Branch)
	}
	for _, a := range body.Actions {
		if err := checkWritePath(a.FilePath); err != nil {
			return err
		}
		if a.Action == "move" && a.PreviousPath != "" {
			if err := checkWritePath(a.PreviousPath); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveAction turns one GitLab action into a Forgejo file operation (nil = nothing to do).
func resolveAction(ctx context.Context, auth, owner, repo, branch string, a gitlabAction) (*fileOp, error) {
	path := a.FilePath // already checked by checkCommit
	existing, err := getFile(ctx, auth, owner, repo, path, branch)
	if err != nil {
		return nil, err
	}
	switch a.Action {
	case "create", "update":
		content := toBase64(a.Content, a.Encoding)
		// Treat create/update as upsert so a stale draft status can't wedge a publish.
		if existing != nil {
			return &fileOp{Operation: "update", Path: path, Content: &content, SHA: existing.SHA}, nil
		}
		return &fileOp{Operation: "create", Path: path, Content: &content}, nil
	case "delete":
		// Already gone: nothing to do (GitLab would error; skipping is friendlier).
		if existing == nil {
			return nil, nil
		}
		return &fileOp{Operation: "delete", Path: path, SHA: existing.SHA}, nil
	case "move":
		if a.PreviousPath == "" {
			return nil, herr(400, "move requires previous_path")
		}
		from, err := getFile(ctx, auth, owner, repo, a.PreviousPath, branch)
		if err != nil {
			return nil, err
		}
		if from == nil {
			return nil, herr(400, "move: %s does not exist", a.PreviousPath)
		}
		content := stripNewlines(from.Content)
		if a.Content != nil {
			content = toBase64(a.Content, a.Encoding)
		}
		return &fileOp{Operation: "update", Path: path, FromPath: a.PreviousPath, Content: &content, SHA: from.SHA}, nil
	default:
		return nil, herr(400, `unsupported action "%s"`, a.Action)
	}
}

func handleCommit(w http.ResponseWriter, r *http.Request, rawID string) (any, error) {
	auth, err := forgejoAuth(r)
	if err != nil {
		return nil, err
	}
	owner, repo, err := parseProject(rawID)
	if err != nil {
		return nil, err
	}
	var body commitRequest
	if err := readJSON(w, r, &body); err != nil {
		return nil, err
	}
	if body.Branch == "" || body.CommitMessage == "" || len(body.Actions) == 0 {
		return nil, herr(400, "branch, commit_message and actions are required")
	}
	if err := checkCommit(body); err != nil {
		return nil, err
	}

	// Forgejo needs the current blob sha for update/delete. Look them up in parallel.
	ops := make([]*fileOp, len(body.Actions))
	errs := make([]error, len(body.Actions))
	var wg sync.WaitGroup
	for i, a := range body.Actions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ops[i], errs[i] = resolveAction(r.Context(), auth, owner, repo, body.Branch, a)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		for _, e := range errs {
			if e != nil {
				return nil, e // first failing action, in request order
			}
		}
	}
	files := make([]fileOp, 0, len(ops))
	for _, op := range ops {
		if op != nil {
			files = append(files, *op)
		}
	}
	if len(files) == 0 {
		return nil, herr(400, "nothing to commit (all deleted files were already absent)")
	}

	// The editor is the author; the committer is always the configured bot identity, whatever the request says.
	committer := cfg.committer
	payload := commitPayload{Branch: body.Branch, Message: body.CommitMessage, Files: files, Author: &committer, Committer: &committer}
	if body.AuthorName != "" && body.AuthorEmail != "" {
		payload.Author = &identity{body.AuthorName, body.AuthorEmail}
	}
	res, err := forgejo(r.Context(), auth, "POST", repoPath(owner, repo)+"/contents", payload)
	if err != nil {
		return nil, err
	}
	if !res.ok() {
		return nil, forgejoError(res, "commit")
	}

	var out struct {
		Commit struct {
			SHA     string `json:"sha"`
			Created string `json:"created"`
			Author  struct {
				Name  string `json:"name"`
				Email string `json:"email"`
				Date  string `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	json.Unmarshal(res.body, &out)
	c := out.Commit
	short := c.SHA
	if len(short) > 8 {
		short = short[:8]
	}
	title, _, _ := strings.Cut(body.CommitMessage, "\n")
	return gitlabCommit{
		ID:          c.SHA,
		ShortID:     short,
		Title:       title,
		Message:     body.CommitMessage,
		AuthorName:  firstNonEmpty(c.Author.Name, body.AuthorName),
		AuthorEmail: firstNonEmpty(c.Author.Email, body.AuthorEmail),
		CreatedAt:   firstNonEmpty(c.Created, c.Author.Date),
		WebURL:      fmt.Sprintf("%s/%s/%s/commit/%s", cfg.forgejoPublicURL, owner, repo, c.SHA),
	}, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var webRe = regexp.MustCompile(`^/([^/]+)/([^/]+)(?:/-/(commit|tree|blob)/(.+))?/?$`)

// webRedirect maps GitLab-style web URLs to Forgejo web URLs.
func webRedirect(pathname, search string) string {
	m := webRe.FindStringSubmatch(pathname)
	if m == nil {
		return cfg.forgejoPublicURL + pathname + search
	}
	owner, repo, kind, rest := m[1], m[2], m[3], m[4]
	base := cfg.forgejoPublicURL + "/" + owner + "/" + repo
	switch kind {
	case "":
		return base
	case "commit":
		return base + "/commit/" + rest
	default:
		return base + "/src/branch/" + rest // tree/<branch> and blob/<branch>/<path>
	}
}
