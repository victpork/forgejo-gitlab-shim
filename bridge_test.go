package main

// MCP client -> bridge -> stub Forgejo. The stub serves fixed objects with Forgejo's paging
// (limit capped at 50, Link header). It is not a real Forgejo: set FORGEJO_SWAGGER to a copy of
// your server's /swagger.v1.json to also check every request and field name against its API.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const bridgeURL = "https://bridge.example.com"

type obj = map[string]any

type stubForgejo struct {
	mu     sync.Mutex
	routes map[string]any // path under /api/v1 -> object, []obj (paged), string (raw) or func(*http.Request) any
	seen   []string       // "path?query" of every request
}

func (s *stubForgejo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1")
	s.mu.Lock()
	s.seen = append(s.seen, path+"?"+r.URL.RawQuery)
	s.mu.Unlock()
	if r.Method != "GET" {
		mockSend(w, 500, obj{"message": "the bridge must only read"})
		return
	}
	if r.Header.Get("Authorization") != "token "+mockToken {
		mockSend(w, 401, obj{"message": "token is required"})
		return
	}
	v, ok := s.routes[path]
	if f, isFunc := v.(func(*http.Request) any); isFunc {
		v = f(r)
	}
	if !ok || v == nil {
		mockSend(w, 404, obj{"message": "not found"})
		return
	}
	switch v := v.(type) {
	case string:
		w.Write([]byte(v))
	case []obj:
		q := r.URL.Query()
		if st := q.Get("state"); st == "open" || st == "closed" {
			v = slices.DeleteFunc(slices.Clone(v), func(o obj) bool { return o["state"] != st })
		}
		if q.Get("limit") == "" { // endpoints that return everything
			mockSend(w, 200, v)
			return
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		page, _ := strconv.Atoi(q.Get("page"))
		limit, page = min(limit, 50), max(page, 1)
		from, to := min((page-1)*limit, len(v)), min(page*limit, len(v))
		if to < len(v) {
			w.Header().Set("Link", `<x>; rel="next"`)
		} else if len(v) > limit {
			w.Header().Set("Link", `<x>; rel="prev"`)
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(v)))
		var body any = v[from:to]
		if strings.HasSuffix(path, "/search") && path != "/repos/issues/search" {
			body = obj{"ok": true, "data": v[from:to]}
		}
		if strings.HasSuffix(path, "/actions/runs") {
			body = obj{"total_count": len(v), "workflow_runs": v[from:to]}
		}
		mockSend(w, 200, body)
	default:
		mockSend(w, 200, v)
	}
}

func user(id int, login string) obj { return obj{"id": id, "login": login, "full_name": ""} }

func issue(n int, title string, more obj) obj {
	i := obj{"id": 1000 + n, "number": n, "title": title, "state": "open", "body": "", "user": user(2, "alex"),
		"created_at": "2026-12-01T00:00:00Z", "updated_at": "2026-12-02T00:00:00Z", "html_url": fmt.Sprintf("%s/kit/site/issues/%d", publicURL, n),
		"repository": obj{"full_name": "kit/site"}}
	for k, v := range more {
		i[k] = v
	}
	return i
}

func labels(names ...string) []obj {
	out := []obj{}
	for i, n := range names {
		out = append(out, obj{"id": i + 1, "name": n, "color": "ff0000"})
	}
	return out
}

const testDiff = "diff --git a/a.txt b/a.txt\nindex 1..2 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+diff --git x\n" +
	"diff --git a/old name b/new name\nsimilarity index 100%\nrename from old name\nrename to new name\n" +
	"diff --git a/logo.png b/logo.png\nindex 3..4 100644\nBinary files a/logo.png and b/logo.png differ\n"

func fixtures() map[string]any {
	const r = "/repos/kit/site"
	repo := func(id int, name string, push bool) obj {
		return obj{"id": id, "name": name, "full_name": "kit/" + name, "default_branch": "main", "private": true, "html_url": publicURL + "/kit/" + name,
			"permissions": obj{"admin": false, "push": push, "pull": true}}
	}
	branches := []obj{}
	for i := range 120 {
		branches = append(branches, obj{"name": fmt.Sprintf("b%03d", i), "commit": obj{"id": "abc", "message": "x\ny"}})
	}
	commits := []obj{}
	for i, who := range []string{"Alex", "Sam", "Alex"} {
		commits = append(commits, obj{"sha": strings.Repeat(strconv.Itoa(i+1), 40), "html_url": "u", "commit": obj{"message": fmt.Sprintf("c%d\n\nbody", i),
			"author": obj{"name": who, "email": strings.ToLower(who) + "@x"}, "committer": obj{"name": who, "date": fmt.Sprintf("2026-12-%02dT00:00:00Z", 20-i)}}})
	}
	pull := func(n int, more obj) obj {
		p := issue(n, fmt.Sprintf("PR %d", n), obj{"head": obj{"ref": "feature/x", "sha": strings.Repeat("a", 40), "repo": repo(1, "site", true)}, "base": obj{"ref": "main"},
			"mergeable": true, "additions": 3, "deletions": 1, "changed_files": 3, "requested_reviewers": []obj{user(3, "sam")}})
		delete(p, "repository")
		for k, v := range more {
			p[k] = v
		}
		return p
	}
	return map[string]any{
		"/user":            user(1, "thomas"),
		"/users/alex":      user(2, "alex"),
		"/users/search":    func(q *http.Request) any { return []obj{user(2, "alex")} },
		"/orgs/kit":        obj{"id": 9, "name": "kit", "full_name": "Kit", "visibility": "limited"},
		"/orgs/kit/repos":  []obj{repo(1, "site", true), repo(2, "secret", true)},
		"/orgs/kit/labels": labels("org-wide"),
		"/user/orgs":       []obj{{"id": 9, "name": "kit", "visibility": "limited"}},
		"/repos/search":    []obj{repo(1, "site", true), repo(2, "secret", true)},
		"/repositories/1":  repo(1, "site", true),
		"/repositories/2":  repo(2, "secret", true),
		r:                  repo(1, "site", true),
		r + "/labels":      labels("bug", "docs"),
		r + "/milestones":  []obj{{"id": 5, "title": "v1", "state": "open"}},
		r + "/branches":    branches,
		r + "/commits":     commits,
		r + "/tags":        []obj{{"name": "v1.0", "commit": obj{"sha": "abc"}}, {"name": "rc-v1", "commit": obj{"sha": "abc"}}},
		r + "/releases":    []obj{{"tag_name": "v1.0", "name": "One", "published_at": "2026-12-01T00:00:00Z", "assets": []obj{{"name": "a", "browser_download_url": "u"}}}},
		r + "/contents": func(*http.Request) any {
			return []obj{{"name": "src", "path": "src", "type": "dir", "sha": "s"}, {"name": "a.txt", "path": "a.txt", "type": "file", "sha": "f"}}
		},
		r + "/contents/src/a.txt": func(q *http.Request) any {
			if ref := q.URL.Query().Get("ref"); ref != "" && ref != "main" && ref != "feature/x" {
				return nil
			}
			return obj{"type": "file", "name": "a.txt", "path": "src/a.txt", "size": 12, "sha": "blob", "content": "b25lCnR3bwp0aHJlZQ=="}
		},
		r + "/contents/logo.png": obj{"type": "file", "name": "logo.png", "path": "logo.png", "size": 3, "content": "AAEC"},
		r + "/git/trees/" + strings.Repeat("1", 40): func(q *http.Request) any {
			if q.URL.Query().Get("page") == "1" {
				return obj{"truncated": true, "tree": []obj{{"path": "src", "type": "tree"}, {"path": "src/a.txt", "type": "blob"}}}
			}
			return obj{"tree": []obj{{"path": "srcs/b", "type": "blob"}, {"path": "src/c", "type": "blob"}}}
		},
		r + "/git/commits/" + strings.Repeat("1", 40):           obj{"sha": strings.Repeat("1", 40), "commit": obj{"message": "c0"}, "stats": obj{"additions": 1, "deletions": 2, "total": 3}, "files": []obj{{"filename": "a.txt", "status": "modified"}}},
		r + "/git/commits/" + strings.Repeat("1", 40) + ".diff": testDiff,
		r + "/issues": []obj{
			issue(1, "one", obj{"labels": labels("bug")}),
			issue(2, "two", obj{"labels": labels("bug", "docs"), "milestone": obj{"id": 5, "title": "v1"}, "assignees": []obj{user(3, "sam")}}),
		},
		r + "/issues/1": issue(1, "one", obj{"body": "text"}),
		r + "/issues/7": issue(7, "PR 7", obj{"pull_request": obj{"merged": false}}),
		r + "/issues/1/comments": func(*http.Request) any {
			return []obj{{"id": 70, "body": "hi", "user": user(3, "sam"), "created_at": "2026-12-03T00:00:00Z"}, {"id": 71, "body": "yo", "user": user(3, "sam"), "created_at": "2026-12-04T00:00:00Z"}}
		},
		r + "/issues/1/timeline": []obj{{"type": "comment"}, {"type": "pull_ref", "ref_issue": issue(7, "PR 7", obj{"pull_request": obj{"merged": true}})},
			{"type": "pull_ref", "ref_issue": issue(8, "hidden", obj{"pull_request": obj{}, "repository": obj{"full_name": "kit/secret"}})}},
		"/repos/issues/search": []obj{issue(1, "one", nil), issue(7, "PR 7", obj{"pull_request": obj{"merged": true}, "state": "closed"}), issue(9, "hidden", obj{"repository": obj{"full_name": "kit/secret"}})},
		r + "/pulls":           []obj{pull(7, nil), pull(6, obj{"state": "closed", "merged": true}), pull(5, obj{"state": "closed"})},
		r + "/pulls/7":         pull(7, nil),
		r + "/pulls/7.diff":    testDiff,
		r + "/pulls/7/files":   []obj{{"filename": "a.txt", "status": "changed", "additions": 1, "deletions": 1}},
		r + "/pulls/7/commits": commits,
		r + "/issues/7/comments": func(*http.Request) any {
			return []obj{{"id": 80, "body": "plain", "user": user(3, "sam"), "created_at": "2026-12-03T00:00:00Z"}}
		},
		r + "/pulls/7/reviews": []obj{
			{"id": 1, "user": user(3, "sam"), "state": "REQUEST_CHANGES", "comments_count": 2, "submitted_at": "2026-12-04T00:00:00Z"},
			{"id": 2, "user": user(3, "sam"), "state": "APPROVED", "body": "ship it", "submitted_at": "2026-12-06T00:00:00Z"},
			{"id": 3, "user": user(1, "thomas"), "state": "PENDING", "body": "draft"},
		},
		r + "/pulls/7/reviews/1/comments": func(*http.Request) any {
			return []obj{{"id": 90, "body": "why?", "path": "a.txt", "position": 4, "resolver": user(2, "alex"), "created_at": "2026-12-04T00:00:00Z"},
				{"id": 91, "body": "because", "path": "a.txt", "position": 4, "created_at": "2026-12-05T00:00:00Z"}}
		},
		r + "/actions/runs": []obj{{"id": 3, "status": "failure", "commit_sha": strings.Repeat("a", 40)}},
	}
}

type bridgeEnv struct {
	t    *testing.T
	url  string
	stub *stubForgejo
}

func setupBridge(t *testing.T) *bridgeEnv {
	t.Helper()
	s := &stubForgejo{routes: fixtures()}
	fsrv := httptest.NewServer(s)
	t.Cleanup(fsrv.Close)
	cfg = config{forgejoURL: fsrv.URL, forgejoPublicURL: publicURL, bridgePort: "1", bridgeURL: bridgeURL, bridgeRepos: []string{"kit/site"}, maxBodyBytes: 1 << 20}
	b := httptest.NewServer(http.HandlerFunc(handleBridge))
	t.Cleanup(b.Close)
	return &bridgeEnv{t, b.URL, s}
}

func (b *bridgeEnv) post(body, token string, headers map[string]string) (*http.Response, []byte) {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.url+mcpPath, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	var raw json.RawMessage
	json.NewDecoder(res.Body).Decode(&raw)
	return res, raw
}

// tool calls a tool and returns its text, which must equal its structured content.
func (b *bridgeEnv) tool(name string, args obj) (text string, isError bool) {
	b.t.Helper()
	body, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": name, "arguments": args}})
	res, raw := b.post(string(body), mockToken, map[string]string{"MCP-Protocol-Version": "2025-11-25"})
	var out struct {
		Result struct {
			Content    []struct{ Text string }
			Structured any `json:"structuredContent"`
			IsError    bool
		}
	}
	mustUnmarshal(b.t, raw, &out)
	if res.StatusCode != 200 || len(out.Result.Content) != 1 {
		b.t.Fatalf("%s: %d %s", name, res.StatusCode, raw)
	}
	text = out.Result.Content[0].Text
	if !out.Result.IsError {
		var v any
		mustUnmarshal(b.t, []byte(text), &v)
		if !reflect.DeepEqual(v, out.Result.Structured) {
			b.t.Fatalf("%s: text and structuredContent differ", name)
		}
	}
	return text, out.Result.IsError
}

// ok calls a tool that must succeed and decodes the reply.
func (b *bridgeEnv) ok(name string, args obj) obj {
	b.t.Helper()
	text, isErr := b.tool(name, args)
	if isErr {
		b.t.Fatalf("%s %v: %s", name, args, text)
	}
	var v obj
	mustUnmarshal(b.t, []byte(text), &v)
	return v
}

// fails calls a tool that must report an error containing want.
func (b *bridgeEnv) fails(name string, args obj, want string) {
	b.t.Helper()
	if text, isErr := b.tool(name, args); !isErr || !strings.Contains(text, want) {
		b.t.Fatalf("%s %v: want error with %q, got isError=%v %s", name, args, want, isErr, text)
	}
}

// at walks a decoded reply: at(v, "a", 0, "b").
func at(v any, path ...any) any {
	for _, k := range path {
		switch k := k.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func column(v any, key string) string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		out = append(out, fmt.Sprint(at(x, key)))
	}
	return strings.Join(out, ",")
}

func TestBridgeSignIn(t *testing.T) {
	b := setupBridge(t)
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	for _, token := range []string{"", "expired"} {
		res, _ := b.post(initialize, token, nil)
		eq(t, res.StatusCode, 401, "status")
		eq(t, res.Header.Get("WWW-Authenticate"), `Bearer resource_metadata="`+bridgeURL+`/.well-known/oauth-protected-resource/api/v4/mcp"`, "challenge")
	}
	res, _ := b.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_user","arguments":{"me":true}}}`, "expired", nil)
	eq(t, res.StatusCode, 401, "a token that expires mid-session leads to a refresh")

	req, _ := http.NewRequest("GET", b.url+"/.well-known/oauth-protected-resource/api/v4/mcp", nil)
	_, meta := do(t, req)
	var m obj
	mustUnmarshal(t, meta, &m)
	eq(t, m["resource"].(string), bridgeURL+"/api/v4/mcp", "resource")
	eq(t, at(m["authorization_servers"], 0).(string), publicURL, "authorization server")
}

func TestBridgeProtocol(t *testing.T) {
	b := setupBridge(t)
	var v obj
	for ask, want := range map[string]string{"2025-06-18": "2025-06-18", "2024-01-01": "2025-11-25"} {
		_, raw := b.post(`{"jsonrpc":"2.0","id":"x","method":"initialize","params":{"protocolVersion":"`+ask+`"}}`, mockToken, nil)
		mustUnmarshal(t, raw, &v)
		eq(t, at(v, "result", "protocolVersion").(string), want, "version")
		eq(t, v["id"].(string), "x", "id")
	}
	res, _ := b.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, mockToken, nil)
	eq(t, res.StatusCode, 202, "notification")
	res, raw := b.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, mockToken, map[string]string{"MCP-Protocol-Version": "2026-07-28"})
	eq(t, res.StatusCode, 400, "newer revision")
	eq(t, len(raw), 0, "empty body, so the client falls back to initialize")
	res, _ = b.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, mockToken, map[string]string{"Origin": "https://evil.example"})
	eq(t, res.StatusCode, 403, "foreign origin")
	res, _ = b.post(`[]`, mockToken, nil)
	eq(t, res.StatusCode, 400, "batch")
	_, raw = b.post(`{"jsonrpc":"2.0","id":1,"method":"nope"}`, mockToken, nil)
	v = nil
	mustUnmarshal(t, raw, &v)
	eq(t, at(v, "error", "code").(float64), -32601, "unknown method")

	_, raw = b.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, mockToken, nil)
	v = nil
	mustUnmarshal(t, raw, &v)
	list := at(v, "result", "tools").([]any)
	eq(t, len(list), len(tools), "tools")
	for _, x := range list {
		if at(x, "annotations", "readOnlyHint") != true || at(x, "inputSchema", "type") != "object" {
			t.Fatalf("bad tool definition: %v", x)
		}
	}
	r := get(t, b.url+"/api/v4/projects/kit%2Fsite/repository/commits", nil)
	eq(t, r.StatusCode, 404, "Studio's endpoints are not on the bridge")
}

func TestStudioListenerHasNoMCP(t *testing.T) {
	env := setup(t)
	req, _ := http.NewRequest("POST", env.shim.URL+mcpPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+mockToken)
	status, _ := do(t, req)
	eq(t, status, 404, "status")
}

func TestBridgeArgumentsAreChecked(t *testing.T) {
	b := setupBridge(t)
	b.fails("list_work_items", obj{"project_id": "kit/site", "health_status_filter": "onTrack"}, `"health_status_filter" is not supported`)
	b.fails("search", obj{"scope": "blobs", "search": "x"}, `"blobs" is not supported`)
	b.fails("search", obj{"scope": "issues"}, `"search" is required`)
	b.fails("list_branches", obj{"id": "kit/site", "page": "two"}, "must be of type integer")
	b.fails("get_work_item", obj{"project_id": "kit/site"}, "provide work_item_iid")
	b.fails("get_project", obj{"url": "https://elsewhere.example/kit/site"}, "url must be on")
	b.fails("get_repository_file", obj{"project_id": "kit/site", "file_path": "../../user"}, "not allowed")
	b.fails("get_project", obj{"project_id": "../user"}, "404")
	b.fails("list_tags", obj{"project_id": "kit/site", "after": "zzz"}, "invalid cursor")
}

func TestBridgeHidesOtherRepos(t *testing.T) {
	b := setupBridge(t)
	b.fails("get_project", obj{"project_id": "kit/secret"}, "404")
	b.fails("get_project", obj{"project_id": "2"}, "404")
	eq(t, column(b.ok("list_projects", nil)["projects"], "path_with_namespace"), "kit/site", "list_projects")
	eq(t, column(b.ok("list_projects", obj{"group_id": "kit"})["projects"], "path_with_namespace"), "kit/site", "group projects")
	eq(t, column(b.ok("search", obj{"scope": "projects", "search": "s"})["items"], "path_with_namespace"), "kit/site", "search projects")
	eq(t, column(b.ok("search", obj{"scope": "issues", "search": "o"})["items"], "title"), "one,PR 7", "search issues")
	eq(t, column(at(b.ok("get_work_item", obj{"project_id": "kit/site", "work_item_iid": 1, "include": []string{"related_merge_requests"}}), "relatedMergeRequests", "nodes"), "iid"), "7", "related")
}

func TestBridgeProjectsGroupsUsers(t *testing.T) {
	b := setupBridge(t)
	for _, args := range []obj{{"project_id": "kit/site"}, {"project_id": 1}, {"url": bridgeURL + "/kit/site"}, {"url": publicURL + "/kit/site/-/issues/1"}} {
		p := b.ok("get_project", args)
		eq(t, p["path_with_namespace"].(string), "kit/site", "path")
		eq(t, p["visibility"].(string), "private", "visibility")
	}
	eq(t, b.ok("get_group", obj{"group_id": "kit"})["visibility"].(string), "internal", "group")
	eq(t, column(b.ok("list_groups", nil)["groups"], "fullPath"), "kit", "groups")
	eq(t, b.ok("get_user", obj{"me": true})["username"].(string), "thomas", "me")
	eq(t, b.ok("get_user", obj{"id": 2})["username"].(string), "alex", "by id")
	eq(t, b.ok("get_user", obj{"username": "alex"})["id"].(float64), 2, "by name")
	b.fails("get_user", obj{"id": 0}, "404")
	b.fails("get_user", obj{"me": true, "id": 2}, "exactly one")
	eq(t, column(b.ok("search_labels", obj{"project_id": "kit/site"})["labels"], "title"), "bug,docs,org-wide", "labels")
	eq(t, column(b.ok("search_labels", obj{"project_id": "kit/site", "search": []string{"BU"}})["labels"], "title"), "bug", "label search")
	eq(t, at(b.ok("list_milestones", obj{"project_id": "kit/site", "state": "active"}), "milestones", 0, "state").(string), "active", "milestone")
}

func TestBridgePagingNeitherSkipsNorRepeats(t *testing.T) {
	b := setupBridge(t)
	var got []string
	for page := 1; ; page++ {
		v := b.ok("list_branches", obj{"id": "kit/site", "page": page, "per_page": 35})
		for _, x := range v["items"].([]any) {
			got = append(got, at(x, "name").(string))
		}
		if at(v, "metadata", "has_more") != true {
			break
		}
	}
	eq(t, len(got), 120, "all branches")
	eq(t, len(slices.Compact(got)), 120, "no repeats")

	// Cursors with a filter that keeps 1 in 10.
	c := &call{ctx: context.Background(), auth: "token " + mockToken}
	got = nil
	cursor := ""
	for {
		items, next, err := collect(c, "/repos/kit/site/branches", nil, 5, cursor, func(x struct{ Name string }) bool { return strings.HasSuffix(x.Name, "7") })
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range items {
			got = append(got, x.Name)
		}
		if cursor = next; cursor == "" {
			break
		}
	}
	eq(t, strings.Join(got, " "), "b007 b017 b027 b037 b047 b057 b067 b077 b087 b097 b107 b117", "filtered")
}

func TestBridgeRepository(t *testing.T) {
	b := setupBridge(t)
	site := func(more obj) obj {
		more["project_id"] = "kit/site"
		return more
	}
	f := b.ok("get_repository_file", site(obj{"file_path": "src/a.txt", "ref": "HEAD", "limit": 1, "offset": 1}))
	eq(t, f["content"].(string), "two\n", "line window")
	eq(t, f["system_instruction"].(string), "More content follows. Continue with offset=2", "instruction")
	for _, u := range []string{bridgeURL + "/kit/site/-/blob/main/src/a.txt", publicURL + "/kit/site/src/branch/feature/x/src/a.txt#L3"} {
		eq(t, b.ok("get_repository_file", obj{"url": u})["content"].(string), "one\ntwo\nthree", u)
	}
	b.fails("get_repository_file", site(obj{"file_path": "logo.png"}), "binary")
	b.fails("get_repository_file", site(obj{"file_path": "nope"}), "404")

	eq(t, column(b.ok("list_repository_tree", site(obj{}))["entries"], "type"), "tree,blob", "directory")
	eq(t, column(b.ok("list_repository_tree", site(obj{"recursive": true, "path": "src"}))["entries"], "path"), "src/a.txt,src/c", "recursive")

	k := b.ok("get_commit", site(obj{"commit_sha": "feature/x", "include": []string{"diff"}, "diff_detail": "full_patch"}))
	eq(t, column(at(k, "diff", "files"), "path"), "a.txt,new name,logo.png", "patches")
	eq(t, at(k, "diff", "stats", "total").(float64), 3, "stats")

	eq(t, column(b.ok("list_commits", site(obj{"author": "alex"}))["commits"], "title"), "c0,c2", "author")
	eq(t, column(b.ok("list_commits", site(obj{"since": "2026-12-19", "until": "2026-12-19T12:00:00Z"}))["commits"], "title"), "", "since is exclusive")
	eq(t, column(b.ok("list_commits", site(obj{"until": "2026-12-19T12:00:00Z"}))["commits"], "title"), "c1,c2", "until")
	eq(t, column(b.ok("list_tags", site(obj{"search": "^v"}))["tags"], "name"), "v1.0", "tags")
	eq(t, at(b.ok("list_releases", site(obj{})), "items", 0, "assets", "count").(float64), 1, "releases")
}

func TestBridgeIssuesAndMergeRequests(t *testing.T) {
	b := setupBridge(t)
	list := func(args obj) string {
		args["project_id"] = "kit/site"
		return column(b.ok("list_work_items", args)["workItems"], "iid")
	}
	eq(t, list(obj{}), "1,2", "all")
	eq(t, list(obj{"label_name": []string{"bug", "docs"}}), "2", "every label must match")
	eq(t, list(obj{"assignee_usernames": []string{"sam"}, "milestone_title": []string{"v1"}}), "2", "assignee and milestone")
	eq(t, list(obj{"created_after": "2026-12-05"}), "", "created_after")
	eq(t, column(b.ok("list_work_items", obj{"group_id": "kit"})["workItems"], "iid"), "1", "group")

	i := b.ok("get_work_item", obj{"url": publicURL + "/kit/site/issues/1", "include": []string{"notes"}, "notes_first": 1})
	eq(t, i["state"].(string), "opened", "state")
	eq(t, column(at(i, "notes", "nodes"), "body"), "hi", "notes")
	eq(t, at(i, "notes", "pageInfo", "endCursor").(string), "1", "notes cursor")
	b.fails("get_work_item", obj{"project_id": "kit/site", "work_item_iid": 7}, "use get_merge_request")

	mrs := func(args obj) string { return column(b.ok("list_merge_requests", args)["mergeRequests"], "iid") }
	eq(t, mrs(obj{"project_id": "kit/site"}), "7,6,5", "all")
	eq(t, mrs(obj{"project_id": "kit/site", "state": "merged"}), "6", "merged")
	eq(t, mrs(obj{"project_id": "kit/site", "state": "closed"}), "5", "closed excludes merged")
	eq(t, mrs(obj{"project_id": "kit/site", "reviewer_username": "SAM", "search": "pr 7"}), "7", "reviewer")
	eq(t, mrs(obj{"scope": "review_requested", "state": "merged"}), "7", "scope")
	b.fails("list_merge_requests", obj{}, "set scope")

	m := b.ok("get_merge_request", obj{"project_id": "kit/site", "merge_request_iid": 7,
		"include": []string{"diffs", "commits", "notes", "discussions", "approvals", "pipelines"}})
	eq(t, m["diffHeadSha"].(string), strings.Repeat("a", 40), "head sha")
	eq(t, column(at(m, "diffs", "nodes"), "newPath"), "a.txt", "diff stats")
	eq(t, len(at(m, "commits", "nodes").([]any)), 3, "commits")
	eq(t, column(at(m, "notes", "nodes"), "body"), "plain,why?,because,ship it", "notes in order, without the unsent draft")
	eq(t, column(at(m, "discussions", "nodes"), "resolved"), "false,true,false", "threads")
	eq(t, len(at(m, "discussions", "nodes", 1, "notes").([]any)), 2, "thread notes")
	eq(t, at(m, "approvals", "approvedBy", 0, "user", "username").(string), "sam", "approval replaces the earlier rejection")
	eq(t, len(at(m, "approvals", "changesRequestedBy").([]any)), 0, "no open rejection")
	eq(t, column(at(m, "pipelines", "nodes"), "status"), "failed", "pipelines")
}

func TestCutLines(t *testing.T) {
	long := strings.Repeat("é", maxFileBytes) // two bytes each, so twice the limit
	w := cutLines("a"+long+"\nend", 0, 10, 0)
	eq(t, w.truncated, true, "truncated")
	got := w.text
	for w.truncated {
		w = cutLines("a"+long+"\nend", w.nextLine, 10, w.nextByte)
		got += w.text
	}
	eq(t, got == "a"+long+"\nend", true, "following the instructions rebuilds the file")
	eq(t, cutLines("", 0, 10, 0).total, 0, "empty file")
	eq(t, cutLines("a\n", 5, 10, 0).returned, 0, "offset past the end")
}

func TestAgainstForgejoSwagger(t *testing.T) {
	file := os.Getenv("FORGEJO_SWAGGER")
	if file == "" {
		t.Skip("set FORGEJO_SWAGGER to a copy of <forgejo>/swagger.v1.json")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Parameters []struct{ Name, In string }
		}
		Definitions map[string]struct{ Properties map[string]any }
	}
	mustUnmarshal(t, raw, &spec)

	// Every request the other tests can cause must exist, with only documented query parameters.
	b := setupBridge(t)
	site := obj{"project_id": "kit/site"}
	with := func(more obj) obj {
		for k, v := range site {
			more[k] = v
		}
		return more
	}
	for _, x := range []struct {
		name string
		args obj
	}{
		{"get_project", obj{"project_id": 1}}, {"list_projects", obj{"search": "s"}}, {"list_projects", obj{"group_id": "kit"}}, {"list_projects", obj{"group_id": "alex"}},
		{"get_group", obj{"group_id": "kit"}}, {"list_groups", nil}, {"get_user", obj{"me": true}}, {"get_user", obj{"id": 2}}, {"get_user", obj{"username": "alex"}},
		{"list_milestones", site}, {"search_labels", site}, {"search", obj{"scope": "projects", "search": "s"}}, {"search", obj{"scope": "users", "search": "s"}},
		{"search", obj{"scope": "issues", "search": "s", "group_id": "kit"}}, {"search", with(obj{"scope": "merge_requests", "search": "s"})}, {"search", with(obj{"scope": "milestones", "search": "v"})},
		{"list_branches", obj{"id": "kit/site"}}, {"get_repository_file", with(obj{"file_path": "src/a.txt", "ref": "main"})}, {"list_repository_tree", with(obj{"ref": "main"})},
		{"list_repository_tree", with(obj{"recursive": true, "ref": "main"})}, {"get_commit", with(obj{"commit_sha": "main", "include": []string{"diff"}, "diff_detail": "full_patch"})},
		{"list_commits", with(obj{"path": "a", "ref_name": "main"})}, {"list_releases", site}, {"list_tags", site},
		{"get_work_item", with(obj{"work_item_iid": 1, "include": []string{"notes", "related_merge_requests"}})},
		{"list_work_items", with(obj{"label_name": []string{"bug"}, "search": "o"})}, {"list_work_items", obj{"group_id": "kit"}},
		{"list_merge_requests", with(obj{"author_username": "alex"})}, {"list_merge_requests", obj{"scope": "created_by_me"}}, {"list_merge_requests", obj{"scope": "assigned_to_me"}},
		{"list_merge_requests", obj{"scope": "review_requested"}},
		{"get_merge_request", with(obj{"merge_request_iid": 7, "include": []string{"diffs", "commits", "notes", "approvals", "pipelines"}})},
		{"get_merge_request", with(obj{"merge_request_iid": 7, "include": []string{"diffs"}, "detail": "full_patch"})},
	} {
		b.tool(x.name, x.args)
	}
	for _, s := range b.stub.seen {
		path, query, _ := strings.Cut(s, "?")
		found := false
		for tmpl, ops := range spec.Paths {
			re := regexp.QuoteMeta(tmpl)
			re = strings.ReplaceAll(re, `\{filepath\}`, `.+`)
			re = regexp.MustCompile(`\\\{\w+\\\}`).ReplaceAllString(re, `[^/]+`)
			op, isGet := ops["get"]
			if !isGet || !regexp.MustCompile("^"+re+"$").MatchString(path) {
				continue
			}
			ok := true
			for _, kv := range strings.Split(query, "&") {
				name, _, _ := strings.Cut(kv, "=")
				ok = ok && (name == "" || slices.ContainsFunc(op.Parameters, func(p struct{ Name, In string }) bool { return p.In == "query" && p.Name == name }))
			}
			found = found || ok
		}
		if !found {
			t.Errorf("not in the API: GET %s", s)
		}
	}

	// Every field the bridge reads must exist in Forgejo's schema.
	for def, v := range map[string]any{"User": fjUser{}, "Repository": fjRepo{}, "Organization": fjOrg{}, "Commit": fjCommit{}, "Label": fjLabel{}, "Milestone": fjMilestone{},
		"Issue": fjIssue{}, "PullRequest": fjPull{}, "Comment": fjComment{}, "ActionRun": fjRun{}, "PRBranchInfo": fjBranchRef{}, "ContentsResponse": contentsEntry{}} {
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if _, ok := spec.Definitions[def].Properties[name]; !ok {
				t.Errorf("%s has no field %q", def, name)
			}
		}
	}
}
