package main

// Shared by the MCP tools: argument access, Forgejo reads, paging, and project/URL lookup.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// call is one tool call by one person.
type call struct {
	ctx  context.Context
	auth string
	args map[string]any
}

func (c *call) str(k string) string    { s, _ := c.args[k].(string); return s }
func (c *call) strs(k string) []string { s, _ := c.args[k].([]string); return s }
func (c *call) flag(k string) bool     { b, _ := c.args[k].(bool); return b }
func (c *call) has(k string) bool      { _, ok := c.args[k]; return ok }
func (c *call) num(k string, def, max int) int {
	n, ok := c.args[k].(int)
	if !ok {
		n = def
	}
	return min(n, max)
}

func (c *call) get(path string, q url.Values, out any) (http.Header, error) {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	r, err := forgejo(c.ctx, c.auth, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	if !r.ok() {
		return nil, forgejoError(r, "Forgejo")
	}
	if s, ok := out.(*string); ok { // .diff endpoints
		*s = string(r.body)
		return r.header, nil
	}
	if err := json.Unmarshal(r.body, out); err != nil {
		return nil, fmt.Errorf("GET %s: bad Forgejo response: %w", path, err)
	}
	return r.header, nil
}

func isStatus(err error, status int) bool {
	he, ok := err.(*httpError)
	return ok && he.status == status
}

// ---------- paging ----------

const (
	rawPageSize = 50 // Forgejo's default maximum; a server set lower just returns shorter pages
	maxRawPages = 20 // per tool call, when a filter keeps few items
)

// listBody reads a JSON array, or the array inside {"data": []} and {"workflow_runs": []}.
type listBody[T any] []T

func (l *listBody[T]) UnmarshalJSON(b []byte) error {
	if b = bytes.TrimSpace(b); len(b) > 0 && b[0] == '{' {
		var w struct {
			Data json.RawMessage `json:"data"`
			Runs json.RawMessage `json:"workflow_runs"`
		}
		if err := json.Unmarshal(b, &w); err != nil {
			return err
		}
		if b = w.Data; b == nil {
			b = w.Runs
		}
		if b == nil {
			return nil
		}
	}
	return json.Unmarshal(b, (*[]T)(l))
}

// morePages reports whether Forgejo has pages after this one. When unsure it says yes, and the
// next page comes back empty.
func morePages(h http.Header, page, n int) bool {
	if n == 0 {
		return false
	}
	if link := h.Get("Link"); link != "" {
		return strings.Contains(link, `rel="next"`)
	}
	if total, err := strconv.Atoi(h.Get("X-Total-Count")); err == nil {
		return page*n < total
	}
	return true
}

// collect returns up to first items that pass keep, starting at cursor, and the cursor for the
// rest ("" = no more). Cursors are "<page>-<index>" into Forgejo's own pages, so filtering here
// never skips or repeats an item. A page can be short while a cursor is still returned.
func collect[T any](c *call, path string, q url.Values, first int, cursor string, keep func(T) bool) ([]T, string, error) {
	page, start := 1, 0
	if cursor != "" {
		p, i, ok := strings.Cut(cursor, "-")
		var e1, e2 error
		page, e1 = strconv.Atoi(p)
		start, e2 = strconv.Atoi(i)
		if !ok || e1 != nil || e2 != nil || page < 1 || start < 0 {
			return nil, "", herr(400, "invalid cursor %q", cursor)
		}
	}
	if q == nil {
		q = url.Values{}
	}
	q.Set("limit", strconv.Itoa(rawPageSize))
	out := []T{}
	if first <= 0 {
		return out, cursor, nil
	}
	for range maxRawPages {
		q.Set("page", strconv.Itoa(page))
		var items listBody[T]
		h, err := c.get(path, q, &items)
		if err != nil {
			return nil, "", err
		}
		more := morePages(h, page, len(items))
		for i := start; i < len(items); i++ {
			if keep != nil && !keep(items[i]) {
				continue
			}
			if out = append(out, items[i]); len(out) == first {
				if i+1 < len(items) {
					return out, fmt.Sprintf("%d-%d", page, i+1), nil
				}
				if more {
					return out, fmt.Sprintf("%d-0", page+1), nil
				}
				return out, "", nil
			}
		}
		if !more {
			return out, "", nil
		}
		page, start = page+1, 0
	}
	return out, fmt.Sprintf("%d-0", page), nil
}

// cursorList runs collect with the tool's first/after parameters.
func cursorList[T any](c *call, path string, q url.Values, keep func(T) bool) ([]T, map[string]any, error) {
	items, next, err := collect(c, path, q, max(1, c.num("first", 20, 100)), c.str("after"), keep)
	return items, pageInfo(next), err
}

func pageInfo(next string) map[string]any {
	var end any
	if next != "" {
		end = next
	}
	return map[string]any{"hasNextPage": next != "", "endCursor": end}
}

// pageList is for tools with page/per_page parameters.
func pageList[T any](c *call, path string, q url.Values, keep func(T) bool) ([]T, map[string]any, error) {
	page, per := max(1, c.num("page", 1, 1000)), max(1, c.num("per_page", 20, 100))
	items, next, err := collect(c, path, q, page*per, "", keep)
	if err != nil {
		return nil, nil, err
	}
	if next != "" && len(items) < page*per {
		return nil, nil, herr(400, "page %d is too deep for this bridge; narrow the filters", page)
	}
	return items[min(len(items), (page-1)*per):], map[string]any{"page": page, "per_page": per, "has_more": next != ""}, nil
}

func mapList[T any](in []T, f func(T) map[string]any) []map[string]any {
	out := make([]map[string]any, len(in))
	for i, x := range in {
		out[i] = f(x)
	}
	return out
}

// ---------- projects, groups and URLs ----------

type project struct{ owner, repo string }

func (p project) full() string { return p.owner + "/" + p.repo }
func (p project) api() string  { return repoPath(p.owner, p.repo) }

func bridgeAllows(fullName string) bool {
	return len(cfg.bridgeRepos) == 0 || slices.Contains(cfg.bridgeRepos, strings.ToLower(fullName))
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// urlPath returns the decoded path segments of a URL on the bridge's or Forgejo's own address.
func urlPath(raw string) ([]string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, herr(400, "invalid url")
	}
	for _, base := range []string{cfg.bridgeURL, cfg.forgejoPublicURL} {
		b, err := url.Parse(base)
		if err != nil || !strings.EqualFold(b.Host, u.Host) {
			continue
		}
		rest, ok := strings.CutPrefix(u.Path+"/", strings.TrimRight(b.Path, "/")+"/")
		if !ok {
			continue
		}
		var segs []string
		for _, s := range strings.Split(rest, "/") {
			if s != "" && s != "-" { // GitLab puts /-/ before issues, blob, commit...
				segs = append(segs, s)
			}
		}
		return segs, nil
	}
	return nil, herr(400, "url must be on %s or %s", cfg.bridgeURL, cfg.forgejoPublicURL)
}

func (c *call) projectByID(id string) (project, error) {
	notFound := herr(404, "404 Project Not Found: %s", id)
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		var r fjRepo
		if _, err := c.get(fmt.Sprintf("/repositories/%d", n), nil, &r); err != nil {
			return project{}, err
		}
		id = r.FullName
	}
	owner, repo, ok := strings.Cut(id, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || !cleanName(owner) || !cleanName(repo) {
		return project{}, herr(404, `404 Project Not Found: %q (expected "owner/repo"; Forgejo has no nested groups)`, id)
	}
	if !bridgeAllows(id) {
		return project{}, notFound
	}
	return project{owner, repo}, nil
}

// cleanName keeps "." and ".." out of Forgejo API paths; everything else is escaped.
func cleanName(s string) bool { return s != "." && s != ".." }

// project resolves the project from project_id (or idKey) and/or url. The remaining URL path
// segments, such as ["issues", "5"], are returned too.
func (c *call) project() (project, []string, error) {
	id := firstNonEmpty(c.str("project_id"), c.str("id"))
	raw := c.str("url")
	if id == "" && raw == "" {
		return project{}, nil, herr(400, "provide the project as project_id (\"owner/repo\") or url")
	}
	var p project
	var rest []string
	if raw != "" {
		segs, err := urlPath(raw)
		if err != nil {
			return p, nil, err
		}
		if len(segs) < 2 {
			return p, nil, herr(400, "url does not point to a project")
		}
		if p, err = c.projectByID(segs[0] + "/" + segs[1]); err != nil {
			return p, nil, err
		}
		rest = segs[2:]
	}
	if id != "" {
		q, err := c.projectByID(id)
		if err != nil {
			return p, nil, err
		}
		if raw != "" && !strings.EqualFold(p.full(), q.full()) {
			return p, nil, herr(400, "url and project_id refer to different projects")
		}
		p = q
	}
	return p, rest, nil
}

// item resolves a project plus an issue or merge request number.
func (c *call) item(iidKey string, kinds ...string) (project, int, error) {
	p, rest, err := c.project()
	if err != nil {
		return p, 0, err
	}
	iid := c.num(iidKey, 0, 1<<31-1)
	if c.has("url") {
		if len(rest) < 2 || !slices.Contains(kinds, rest[0]) {
			return p, 0, herr(400, "url is not a link to the expected kind of item")
		}
		n, err := strconv.Atoi(rest[1])
		if err != nil || (iid != 0 && iid != n) {
			return p, 0, herr(400, "url and %s do not match", iidKey)
		}
		iid = n
	}
	if iid <= 0 {
		return p, 0, herr(400, "provide %s, or a url", iidKey)
	}
	return p, iid, nil
}

// group returns the group name from group_id or a one-segment url, or "" when neither is given.
func (c *call) group() (string, error) {
	g := c.str("group_id")
	if raw := c.str("url"); raw != "" && g == "" {
		segs, err := urlPath(raw)
		if err != nil {
			return "", err
		}
		if len(segs) > 1 && segs[0] == "groups" {
			segs = segs[1:]
		}
		if len(segs) != 1 {
			return "", nil
		}
		g = segs[0]
	}
	if _, err := strconv.Atoi(g); err == nil {
		return "", herr(400, "Forgejo can't look up a group by number; use its name")
	}
	if strings.Contains(g, "/") || !cleanName(g) {
		return "", herr(404, "404 Group Not Found: %s (Forgejo has no subgroups)", g)
	}
	return g, nil
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// commitSHA turns a branch or tag into a commit, because Forgejo takes only the last path
// segment in /git/commits/{sha} and branch names may contain "/". "" and HEAD = default branch.
func (c *call) commitSHA(p project, ref string) (string, error) {
	if shaRe.MatchString(ref) {
		return ref, nil
	}
	q := url.Values{"limit": {"1"}, "stat": {"false"}, "verification": {"false"}, "files": {"false"}}
	if ref != "" && ref != "HEAD" {
		q.Set("sha", ref)
	}
	var commits []fjCommit
	if _, err := c.get(p.api()+"/commits", q, &commits); err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return "", herr(404, "404 Commit Not Found: %s", ref)
	}
	return commits[0].SHA, nil
}
