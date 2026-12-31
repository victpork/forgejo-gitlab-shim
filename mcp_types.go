package main

// The parts of Forgejo's API responses the bridge reads, and their GitLab shapes.

import (
	"strings"
	"time"
)

type fjUser struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	FullName string `json:"full_name"`
	HTMLURL  string `json:"html_url"`
	Active   bool   `json:"active"`
	Prohibit bool   `json:"prohibit_login"`
}

// brief is the user shape used inside other objects.
func (u *fjUser) brief() any {
	if u == nil || u.Login == "" {
		return nil
	}
	return map[string]any{"id": u.ID, "username": u.Login, "name": firstNonEmpty(u.FullName, u.Login)}
}

func briefs(us []fjUser) []any {
	out := make([]any, len(us))
	for i := range us {
		out[i] = us[i].brief()
	}
	return out
}

func hasUser(us []fjUser, login string) bool {
	for _, u := range us {
		if strings.EqualFold(u.Login, login) {
			return true
		}
	}
	return false
}

type fjRepo struct {
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	FullName      string   `json:"full_name"`
	Description   string   `json:"description"`
	DefaultBranch string   `json:"default_branch"`
	HTMLURL       string   `json:"html_url"`
	CloneURL      string   `json:"clone_url"`
	SSHURL        string   `json:"ssh_url"`
	Private       bool     `json:"private"`
	Internal      bool     `json:"internal"`
	Archived      bool     `json:"archived"`
	Empty         bool     `json:"empty"`
	Topics        []string `json:"topics"`
	UpdatedAt     string   `json:"updated_at"`
	Permissions   struct {
		Admin bool `json:"admin"`
		Push  bool `json:"push"`
		Pull  bool `json:"pull"`
	} `json:"permissions"`
}

func (r fjRepo) visibility() string {
	switch {
	case r.Private:
		return "private"
	case r.Internal: // belongs to an organization only signed-in users can see
		return "internal"
	}
	return "public"
}

func (r fjRepo) gitlab() map[string]any {
	var branch any
	if !r.Empty && r.DefaultBranch != "" {
		branch = r.DefaultBranch
	}
	return map[string]any{
		"id": r.ID, "name": r.Name, "path_with_namespace": r.FullName, "description": r.Description,
		"default_branch": branch, "visibility": r.visibility(), "archived": r.Archived, "topics": r.Topics,
		"web_url": r.HTMLURL, "http_url_to_repo": r.CloneURL, "ssh_url_to_repo": r.SSHURL, "last_activity_at": r.UpdatedAt,
	}
}

type fjOrg struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	FullName   string `json:"full_name"`
	Visibility string `json:"visibility"`
}

func (o fjOrg) visibility() string {
	if o.Visibility == "limited" {
		return "internal"
	}
	return o.Visibility
}

func (o fjOrg) gitlab() map[string]any {
	return map[string]any{
		"id": o.ID, "fullPath": o.Name, "name": firstNonEmpty(o.FullName, o.Name), "visibility": o.visibility(),
		"webUrl": cfg.forgejoPublicURL + "/" + encodePath(o.Name), "parent": nil,
	}
}

type fjCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Message   string    `json:"message"`
		Author    fjGitUser `json:"author"`
		Committer fjGitUser `json:"committer"`
	} `json:"commit"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Stats *struct {
		Additions int `json:"additions"`
		Deletions int `json:"deletions"`
		Total     int `json:"total"`
	} `json:"stats"`
	Files []struct {
		Filename string `json:"filename"`
		Status   string `json:"status"`
	} `json:"files"`
}

type fjGitUser struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

func (k fjCommit) gitlab() map[string]any {
	title, _, _ := strings.Cut(k.Commit.Message, "\n")
	parents := make([]string, len(k.Parents))
	for i, p := range k.Parents {
		parents[i] = p.SHA
	}
	return map[string]any{
		"id": k.SHA, "short_id": k.SHA[:min(8, len(k.SHA))], "title": title, "message": k.Commit.Message,
		"author_name": k.Commit.Author.Name, "author_email": k.Commit.Author.Email, "authored_date": k.Commit.Author.Date,
		"committer_name": k.Commit.Committer.Name, "committer_email": k.Commit.Committer.Email, "committed_date": k.Commit.Committer.Date,
		"parent_ids": parents, "web_url": k.HTMLURL,
	}
}

type fjLabel struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

func labelNames(ls []fjLabel) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Name
	}
	return out
}

// hasLabels reports whether every wanted label is present (GitLab's rule; Forgejo matches any).
func hasLabels(have []fjLabel, want []string) bool {
	for _, w := range want {
		found := false
		for _, l := range have {
			found = found || strings.EqualFold(l.Name, strings.TrimSpace(w))
		}
		if !found {
			return false
		}
	}
	return true
}

type fjMilestone struct {
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	State        string `json:"state"`
	DueOn        string `json:"due_on"`
	CreatedAt    string `json:"created_at"`
	OpenIssues   int    `json:"open_issues"`
	ClosedIssues int    `json:"closed_issues"`
}

func (m *fjMilestone) brief() any {
	if m == nil || m.ID == 0 {
		return nil
	}
	return map[string]any{"id": m.ID, "title": m.Title, "dueDate": orNull(m.DueOn)}
}

type fjIssue struct {
	ID          int64        `json:"id"`
	Number      int          `json:"number"`
	Title       string       `json:"title"`
	Body        string       `json:"body"`
	State       string       `json:"state"`
	HTMLURL     string       `json:"html_url"`
	User        *fjUser      `json:"user"`
	Assignees   []fjUser     `json:"assignees"`
	Labels      []fjLabel    `json:"labels"`
	Milestone   *fjMilestone `json:"milestone"`
	Comments    int          `json:"comments"`
	Locked      bool         `json:"is_locked"`
	DueDate     string       `json:"due_date"`
	CreatedAt   string       `json:"created_at"`
	UpdatedAt   string       `json:"updated_at"`
	ClosedAt    string       `json:"closed_at"`
	PullRequest *struct {
		Merged bool `json:"merged"`
		Draft  bool `json:"draft"`
	} `json:"pull_request"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// compact is the shape list_work_items and search return. repo is used when Forgejo left it out.
func (i fjIssue) compact(repo string) map[string]any {
	if i.Repository != nil && i.Repository.FullName != "" {
		repo = i.Repository.FullName
	}
	mark, state, typ := "#", glState(i.State, false), "Issue"
	out := map[string]any{}
	if i.PullRequest != nil {
		mark, state, typ = "!", glState(i.State, i.PullRequest.Merged), "MergeRequest"
		out["draft"] = i.PullRequest.Draft
	}
	out["id"], out["iid"], out["title"], out["state"], out["type"] = i.ID, i.Number, i.Title, state, typ
	out["webUrl"], out["reference"], out["projectPath"] = i.HTMLURL, repo+mark+itoa(i.Number), repo
	out["author"], out["labels"] = i.User.brief(), labelNames(i.Labels)
	out["createdAt"], out["updatedAt"] = i.CreatedAt, i.UpdatedAt
	return out
}

type fjBranchRef struct {
	Ref  string  `json:"ref"`
	SHA  string  `json:"sha"`
	Repo *fjRepo `json:"repo"`
}

type fjPull struct {
	ID        int64        `json:"id"`
	Number    int          `json:"number"`
	Title     string       `json:"title"`
	Body      string       `json:"body"`
	State     string       `json:"state"`
	Draft     bool         `json:"draft"`
	Merged    bool         `json:"merged"`
	Mergeable bool         `json:"mergeable"`
	Locked    bool         `json:"is_locked"`
	HTMLURL   string       `json:"html_url"`
	User      *fjUser      `json:"user"`
	Assignees []fjUser     `json:"assignees"`
	Reviewers []fjUser     `json:"requested_reviewers"`
	Labels    []fjLabel    `json:"labels"`
	Milestone *fjMilestone `json:"milestone"`
	Head      fjBranchRef  `json:"head"`
	Base      fjBranchRef  `json:"base"`
	MergeBase string       `json:"merge_base"`
	MergeSHA  string       `json:"merge_commit_sha"`
	MergedBy  *fjUser      `json:"merged_by"`
	Comments  int          `json:"comments"`
	Additions int          `json:"additions"`
	Deletions int          `json:"deletions"`
	Changed   int          `json:"changed_files"`
	CreatedAt string       `json:"created_at"`
	UpdatedAt string       `json:"updated_at"`
	MergedAt  string       `json:"merged_at"`
	ClosedAt  string       `json:"closed_at"`
}

func (p fjPull) compact(repo string) map[string]any {
	return map[string]any{
		"id": p.ID, "iid": p.Number, "title": p.Title, "state": glState(p.State, p.Merged), "draft": p.Draft,
		"sourceBranch": p.Head.Ref, "targetBranch": p.Base.Ref, "webUrl": p.HTMLURL, "projectPath": repo,
		"author": p.User.brief(), "assignees": briefs(p.Assignees), "reviewers": briefs(p.Reviewers),
		"labels": labelNames(p.Labels), "milestone": p.Milestone.brief(),
		"createdAt": p.CreatedAt, "updatedAt": p.UpdatedAt, "mergedAt": orNull(p.MergedAt),
	}
}

type fjComment struct {
	ID        int64   `json:"id"`
	Body      string  `json:"body"`
	User      *fjUser `json:"user"`
	HTMLURL   string  `json:"html_url"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

func (k fjComment) note() map[string]any {
	return map[string]any{
		"id": k.ID, "body": k.Body, "author": k.User.brief(), "createdAt": k.CreatedAt, "updatedAt": k.UpdatedAt,
		"url": k.HTMLURL, "discussion": map[string]any{"id": "comment-" + itoa(int(k.ID)), "resolvable": false, "resolved": false},
	}
}

// glState converts Forgejo's open/closed (plus merged) to GitLab's words.
func glState(state string, merged bool) string {
	switch {
	case merged:
		return "merged"
	case state == "open":
		return "opened"
	}
	return state
}

// fjState converts a GitLab state filter. GitLab's default is every state; Forgejo's is open.
func fjState(state string) string {
	switch state {
	case "opened", "active":
		return "open"
	case "closed", "merged":
		return "closed"
	}
	return "all"
}

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// parseTime accepts a date or an RFC 3339 time.
func parseTime(name, s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, herr(400, "%s: use an ISO 8601 date or time", name)
}

// timeWindow reads two optional time parameters and returns a filter for them.
func (c *call) timeWindow(afterKey, beforeKey string) (func(string) bool, error) {
	var after, before time.Time
	var err error
	if s := c.str(afterKey); s != "" {
		if after, err = parseTime(afterKey, s); err != nil {
			return nil, err
		}
	}
	if s := c.str(beforeKey); s != "" {
		if before, err = parseTime(beforeKey, s); err != nil {
			return nil, err
		}
	}
	return func(s string) bool {
		if after.IsZero() && before.IsZero() {
			return true
		}
		t, err := time.Parse(time.RFC3339, s)
		return err == nil && (after.IsZero() || t.After(after)) && (before.IsZero() || t.Before(before))
	}, nil
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}
