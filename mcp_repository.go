package main

// Repository tools: branches, files, tree, commits, releases, tags.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

func listBranches(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	type branch struct {
		Name      string `json:"name"`
		Protected bool   `json:"protected"`
		Commit    struct {
			ID        string `json:"id"`
			Message   string `json:"message"`
			Timestamp string `json:"timestamp"`
		} `json:"commit"`
	}
	items, meta, err := pageList(c, p.api()+"/branches", nil, func(b branch) bool { return containsFold(b.Name, c.str("search")) })
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": mapList(items, func(b branch) map[string]any {
		title, _, _ := strings.Cut(b.Commit.Message, "\n")
		return map[string]any{"name": b.Name, "protected": b.Protected,
			"commit": map[string]any{"id": b.Commit.ID, "title": title, "committed_date": b.Commit.Timestamp}}
	}), "metadata": meta}, nil
}

const maxFileBytes = 32 << 10

func getRepositoryFile(c *call) (any, error) {
	p, rest, err := c.project()
	if err != nil {
		return nil, err
	}
	path, ref := c.str("file_path"), c.str("ref")
	var f *contentsEntry
	if c.has("url") {
		if path != "" || ref != "" {
			return nil, herr(400, "provide url, or project_id with file_path and ref, not both")
		}
		if f, ref, err = c.fileFromURL(p, rest); err != nil {
			return nil, err
		}
		path = f.Path
	} else {
		if err := checkPath(path); err != nil {
			return nil, err
		}
		if ref == "HEAD" {
			ref = ""
		}
		if f, err = getFile(c.ctx, c.auth, p.owner, p.repo, path, ref); err != nil {
			return nil, err
		}
	}
	if f == nil {
		return nil, herr(404, "404 File Not Found: %s", path)
	}
	raw, err := base64.StdEncoding.DecodeString(stripNewlines(f.Content))
	if err != nil {
		return nil, fmt.Errorf("read %s: bad base64 from Forgejo: %w", path, err)
	}
	if len(raw) == 0 && f.Size > 0 {
		return nil, herr(422, "%s is too large for Forgejo's API (%d bytes)", path, f.Size)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, herr(422, "%s is a binary file", path)
	}
	if bytes.HasPrefix(raw, []byte("version https://git-lfs.github.com/spec/")) {
		return nil, herr(422, "%s is stored in Git LFS", path)
	}
	offset := c.num("offset", 0, 1<<31-1)
	w := cutLines(string(raw), offset, max(1, c.num("limit", 500, 2000)), c.num("line_byte_offset", 0, 1<<31-1))
	out := map[string]any{
		"file_path": path, "ref": firstNonEmpty(ref, "HEAD"), "blob_id": f.SHA, "last_commit_id": f.LastCommitSHA, "content": w.text,
		"metadata": map[string]any{"total_lines": w.total, "returned_lines": w.returned, "truncated": w.truncated, "size_bytes": f.Size},
	}
	if w.truncated {
		out["system_instruction"] = fmt.Sprintf("More content follows. Continue with offset=%d", w.nextLine)
		if w.nextByte > 0 {
			out["system_instruction"] = fmt.Sprintf("The line was cut. Continue with offset=%d and line_byte_offset=%d", w.nextLine, w.nextByte)
		}
	}
	return out, nil
}

type lineWindow struct {
	text               string
	total, returned    int
	truncated          bool
	nextLine, nextByte int
}

// cutLines returns limit lines from offset, starting skip bytes into the first, within maxFileBytes.
func cutLines(s string, offset, limit, skip int) lineWindow {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	w := lineWindow{total: len(lines)}
	var b strings.Builder
	i := offset
	for ; i < len(lines) && w.returned < limit; i++ {
		line, base := lines[i], 0
		if i == offset && skip > 0 {
			base = min(skip, len(line))
			line = line[base:]
		}
		if room := maxFileBytes - b.Len(); len(line) > room {
			if b.Len() > 0 { // stop before this line; the next call starts with it
				break
			}
			for room > 0 && !utf8.RuneStart(line[room]) {
				room--
			}
			w.text, w.returned, w.truncated, w.nextLine, w.nextByte = line[:room], 1, true, i, base+room
			return w
		}
		b.WriteString(line)
		w.returned++
	}
	w.text, w.truncated, w.nextLine = b.String(), i < len(lines), i
	return w
}

// refAndPath splits the end of a blob or tree URL. GitLab: blob/<ref>/<path>; Forgejo:
// src/branch|tag|commit/<ref>/<path>. A ref may contain "/", so every split is a candidate.
func refAndPath(rest []string) []string {
	switch {
	case len(rest) > 1 && (rest[0] == "blob" || rest[0] == "tree"):
		return rest[1:]
	case len(rest) > 2 && rest[0] == "src" && slices.Contains([]string{"branch", "tag", "commit"}, rest[1]):
		return rest[2:]
	}
	return nil
}

func (c *call) fileFromURL(p project, rest []string) (*contentsEntry, string, error) {
	segs := refAndPath(rest)
	for i := 1; i < len(segs) && i <= 5; i++ {
		ref, path := strings.Join(segs[:i], "/"), strings.Join(segs[i:], "/")
		if err := checkPath(path); err != nil {
			return nil, "", err
		}
		f, err := getFile(c.ctx, c.auth, p.owner, p.repo, path, ref)
		if f != nil || err != nil {
			return f, ref, err
		}
	}
	return nil, "", herr(404, "404 File Not Found: the url does not point to a file")
}

func listRepositoryTree(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	dir, ref := strings.Trim(c.str("path"), "/"), c.str("ref")
	if dir != "" {
		if err := checkPath(dir); err != nil {
			return nil, err
		}
	}
	var entries []map[string]any
	if c.flag("recursive") {
		entries, err = c.recursiveTree(p, ref, dir)
	} else {
		entries, err = c.directory(p, ref, dir)
	}
	if err != nil {
		return nil, err
	}
	items, info, err := window(entries, 100, c.str("after"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"entries": items, "pageInfo": info}, nil
}

func (c *call) directory(p project, ref, dir string) ([]map[string]any, error) {
	path, q := p.api()+"/contents", url.Values{}
	if dir != "" {
		path += "/" + encodePath(dir)
	}
	if ref != "" && ref != "HEAD" {
		q.Set("ref", ref)
	}
	var raw json.RawMessage
	if _, err := c.get(path, q, &raw); err != nil {
		return nil, err
	}
	var list []contentsEntry
	if json.Unmarshal(raw, &list) != nil { // one object = a file
		return nil, herr(400, "%s is not a directory", dir)
	}
	return mapList(list, func(e contentsEntry) map[string]any {
		typ := map[string]string{"dir": "tree", "submodule": "commit"}[e.Type]
		return map[string]any{"name": e.Name, "path": e.Path, "type": firstNonEmpty(typ, "blob"), "id": e.SHA}
	}), nil
}

func (c *call) recursiveTree(p project, ref, dir string) ([]map[string]any, error) {
	sha, err := c.commitSHA(p, ref)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for page := 1; page <= maxRawPages; page++ {
		var t struct {
			Tree []struct {
				Path string `json:"path"`
				Type string `json:"type"`
				Mode string `json:"mode"`
				SHA  string `json:"sha"`
			} `json:"tree"`
			Truncated bool `json:"truncated"`
		}
		q := url.Values{"recursive": {"true"}, "page": {itoa(page)}, "per_page": {"1000"}}
		if _, err := c.get(p.api()+"/git/trees/"+sha, q, &t); err != nil {
			return nil, err
		}
		for _, e := range t.Tree {
			if dir == "" || strings.HasPrefix(e.Path, dir+"/") {
				out = append(out, map[string]any{"name": e.Path[strings.LastIndex(e.Path, "/")+1:], "path": e.Path, "type": e.Type, "mode": e.Mode, "id": e.SHA})
			}
		}
		if !t.Truncated { // Forgejo's "there are more pages"
			if dir != "" && len(out) == 0 {
				return nil, herr(404, "404 Tree Not Found: %s", dir)
			}
			return out, nil
		}
	}
	return nil, herr(422, "the repository has too many files to list recursively; list one directory at a time")
}

// window pages through a list that Forgejo returns whole. The cursor is the next index.
func window[T any](items []T, first int, after string) ([]T, map[string]any, error) {
	start := 0
	if after != "" {
		if _, err := fmt.Sscanf(after, "%d", &start); err != nil || start < 0 {
			return nil, nil, herr(400, "invalid cursor %q", after)
		}
	}
	start = min(start, len(items))
	end := min(start+first, len(items))
	next := ""
	if end < len(items) {
		next = itoa(end)
	}
	return items[start:end], pageInfo(next), nil
}

func getCommit(c *call) (any, error) {
	p, rest, err := c.project()
	if err != nil {
		return nil, err
	}
	ref := c.str("commit_sha")
	if c.has("url") {
		if len(rest) < 2 || rest[0] != "commit" {
			return nil, herr(400, "url is not a link to a commit")
		}
		if ref != "" && ref != rest[1] {
			return nil, herr(400, "url and commit_sha do not match")
		}
		ref = rest[1]
	}
	if ref == "" {
		return nil, herr(400, "provide commit_sha, or a url")
	}
	sha, err := c.commitSHA(p, ref)
	if err != nil {
		return nil, err
	}
	var k fjCommit
	if _, err := c.get(p.api()+"/git/commits/"+sha, url.Values{"verification": {"false"}}, &k); err != nil {
		return nil, err
	}
	out := k.gitlab()
	if slices.Contains(c.strs("include"), "diff") {
		diff := map[string]any{"stats": k.Stats, "files": k.Files}
		if c.str("diff_detail") == "full_patch" {
			var text string
			if _, err := c.get(p.api()+"/git/commits/"+k.SHA+".diff", nil, &text); err != nil {
				return nil, err
			}
			diff["files"], diff["truncated"] = capPatches(splitDiff(text))
		}
		out["diff"] = diff
	}
	return out, nil
}

func listCommits(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	stats := c.flag("with_stats")
	q := url.Values{"stat": {fmt.Sprint(stats)}, "verification": {"false"}, "files": {"false"}}
	if r := c.str("ref_name"); r != "" && r != "HEAD" {
		q.Set("sha", r)
	}
	if path := c.str("path"); path != "" {
		q.Set("path", path)
	}
	inWindow, err := c.timeWindow("since", "until")
	if err != nil {
		return nil, err
	}
	items, info, err := cursorList(c, p.api()+"/commits", q, func(k fjCommit) bool {
		a := c.str("author")
		return inWindow(k.Commit.Committer.Date) && (a == "" || containsFold(k.Commit.Author.Name, a) || containsFold(k.Commit.Author.Email, a))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"commits": mapList(items, func(k fjCommit) map[string]any {
		m := k.gitlab()
		delete(m, "message")
		if stats {
			m["stats"] = k.Stats
		}
		return m
	}), "pageInfo": info}, nil
}

func listReleases(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	type release struct {
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		PublishedAt string `json:"published_at"`
		Prerelease  bool   `json:"prerelease"`
		HTMLURL     string `json:"html_url"`
		Assets      []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	items, meta, err := pageList[release](c, p.api()+"/releases", url.Values{"draft": {"false"}}, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": mapList(items, func(r release) map[string]any {
		links := []any{}
		for _, a := range r.Assets[:min(5, len(r.Assets))] {
			links = append(links, map[string]string{"name": a.Name, "url": a.URL})
		}
		return map[string]any{"tag_name": r.TagName, "name": r.Name, "released_at": r.PublishedAt, "upcoming": false, "prerelease": r.Prerelease,
			"web_url": r.HTMLURL, "assets": map[string]any{"count": len(r.Assets), "links": links}}
	}), "metadata": meta}, nil
}

func listTags(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	type tag struct {
		Name   string `json:"name"`
		Commit *struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	term, atStart := strings.CutPrefix(c.str("search"), "^")
	term, atEnd := strings.CutSuffix(term, "$")
	term = strings.ToLower(term)
	items, info, err := cursorList(c, p.api()+"/tags", nil, func(t tag) bool {
		n := strings.ToLower(t.Name)
		return strings.Contains(n, term) && (!atStart || strings.HasPrefix(n, term)) && (!atEnd || strings.HasSuffix(n, term)) && (!atStart || !atEnd || n == term)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": mapList(items, func(t tag) map[string]any {
		return map[string]any{"name": t.Name, "commit": t.Commit}
	}), "pageInfo": info}, nil
}
