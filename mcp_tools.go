package main

// The tool list, and the tools for projects, groups, users, labels, milestones and search.
// Names and parameters follow GitLab's; parameters Forgejo can't honour are left out.

import (
	"errors"
	"net/url"
	"strings"
)

const bridgeVersion = "0.1.0"

var (
	pURL     = param{name: "url", typ: "string", desc: "Web URL of the project or item, instead of the ID parameters."}
	pProject = param{name: "project_id", typ: "string", desc: "Project path (\"owner/repo\") or numeric ID."}
	pID      = param{name: "id", typ: "string", desc: "Project path (\"owner/repo\") or numeric ID.", required: true}
	pGroup   = param{name: "group_id", typ: "string", desc: "Group (organization or user) name."}
	pFirst   = param{name: "first", typ: "integer", desc: "Number of items to return. Default 20, maximum 100."}
	pAfter   = param{name: "after", typ: "string", desc: "Cursor for the next page: endCursor from the previous response."}
	pPage    = param{name: "page", typ: "integer", desc: "Page number. Default 1."}
	pPerPage = param{name: "per_page", typ: "integer", desc: "Items per page. Default 20, maximum 100."}
	pVis     = param{name: "visibility", typ: "string", desc: "Filter by visibility.", enum: []string{"public", "internal", "private"}}
)

func str(name, desc string) param { return param{name: name, typ: "string", desc: desc} }
func enum(name, desc string, v ...string) param {
	return param{name: name, typ: "string", desc: desc, enum: v}
}
func req(p param) param { p.required = true; return p }

// Assigned in init because the tools refer to code that reads this list.
var tools []tool

func init() {
	tools = []tool{
		{"get_mcp_server_version", "Returns the version of this GitLab-compatible MCP server.", nil,
			func(*call) (any, error) { return map[string]any{"version": bridgeVersion, "backend": "Forgejo"}, nil }},

		{"get_project", "Returns metadata for one project: numeric ID, full path, default branch, visibility and web URL.",
			[]param{pURL, pProject}, getProject},
		{"list_projects", "Lists projects you own or contribute to, or every project of a group you can see when group_id is given.",
			[]param{pGroup, str("search", "Search in name and description."), pVis,
				enum("archived", "Archived projects. Default exclude.", "only", "include", "exclude"),
				enum("min_access_level", "Minimum access you must have. Forgejo's read, write and admin rights are shown as reporter, developer and maintainer.",
					"guest", "planner", "reporter", "developer", "maintainer", "owner"),
				pFirst, pAfter}, listProjects},
		{"get_group", "Returns metadata for one group (a Forgejo organization).", []param{pURL, pGroup}, getGroup},
		{"list_groups", "Lists the groups (Forgejo organizations) you belong to. There are no subgroups.",
			[]param{str("search", "Search by name."), pVis, pFirst, pAfter}, listGroups},
		{"get_user", "Gets one user, by exactly one of username, id or me.",
			[]param{str("username", "Username."), {name: "id", typ: "integer", desc: "Numeric user ID."},
				{name: "me", typ: "boolean", desc: "true = the signed-in user."}}, getUser},
		{"list_milestones", "Lists the milestones of a project.",
			[]param{pURL, pProject, enum("state", "Default is every state.", "active", "closed"), str("search", "Filter by title."), pFirst, pAfter}, listMilestones},
		{"search_labels", "Lists or searches the labels of a project or group. Project results include the group's labels.",
			[]param{pProject, pGroup, {name: "search", typ: "strings", desc: "One or more terms; labels matching any of them are returned."}}, searchLabels},
		{"search", "Searches projects, issues, merge requests, users or milestones. Forgejo's API has no code or commit search: find files with list_repository_tree and read them with get_repository_file.",
			[]param{req(enum("scope", "What to search. milestones needs project_id.", "projects", "issues", "work_items", "merge_requests", "users", "milestones")),
				req(str("search", "Search term.")), pProject, pGroup,
				enum("state", "For issues, work_items and merge_requests. Default all.", "opened", "closed", "merged", "all"), pPage, pPerPage}, search},

		{"list_branches", "Lists the branches of a project.", []param{pID, str("search", "Filter by name."), pPage, pPerPage}, listBranches},
		{"get_repository_file", "Reads one text file at a branch, tag or commit. Returns up to 32 KiB; system_instruction says how to continue.",
			[]param{pURL, pProject, str("file_path", "Path relative to the repository root. Required without url."),
				str("ref", "Branch, tag or commit SHA. HEAD = default branch."),
				{name: "offset", typ: "integer", desc: "Zero-based line to start from. Default 0."},
				{name: "limit", typ: "integer", desc: "Maximum number of lines. Default 500, maximum 2000."},
				{name: "line_byte_offset", typ: "integer", desc: "Byte position in the first line, to continue a very long line."}}, getRepositoryFile},
		{"list_repository_tree", "Lists files and directories at a path and ref. Returns up to 100 entries per call, without file contents.",
			[]param{pURL, pProject, str("path", "Directory. Default is the root."), str("ref", "Branch, tag or commit SHA. Default is the default branch."),
				{name: "recursive", typ: "boolean", desc: "Include all subdirectories."}, pAfter}, listRepositoryTree},
		{"get_commit", "Returns one commit, optionally with its diff.",
			[]param{pURL, pProject, str("commit_sha", "Commit SHA, branch or tag. Required without url."),
				{name: "include", typ: "strings", desc: "Extra data to return.", enum: []string{"diff"}},
				enum("diff_detail", "stats (default) = totals and changed files, full_patch = patch text.", "stats", "full_patch")}, getCommit},
		{"list_commits", "Lists commits, newest first.",
			[]param{pURL, pProject, str("ref_name", "Branch, tag or SHA. Default is the default branch."), str("author", "Filter by author name or email."),
				str("path", "Only commits that touch this file."), str("since", "Committed after this ISO 8601 date or time."), str("until", "Committed before this ISO 8601 date or time."),
				{name: "with_stats", typ: "boolean", desc: "Include line counts."}, pFirst, pAfter}, listCommits},
		{"list_releases", "Lists releases, newest first, without release notes.", []param{pURL, pProject, pPage, pPerPage}, listReleases},
		{"list_tags", "Lists tags.", []param{pURL, pProject, str("search", "Filter by name. ^ anchors the start and $ the end."), pFirst, pAfter}, listTags},

		{"get_work_item_types", "Lists the work item types. Forgejo has one: Issue.", []param{pURL, pProject, pGroup},
			func(*call) (any, error) {
				return map[string]any{"types": []any{map[string]any{"name": "Issue", "widgets": []string{"ASSIGNEES", "DESCRIPTION", "LABELS", "MILESTONE", "NOTES", "START_AND_DUE_DATE"}}}}, nil
			}},
		{"get_work_item", "Returns one issue with its description, labels, assignees, milestone and due date.",
			[]param{pURL, pProject, {name: "work_item_iid", typ: "integer", desc: "Issue number. Required without url."},
				{name: "include", typ: "strings", desc: "Extra data to return.", enum: []string{"notes", "related_merge_requests"}},
				{name: "notes_first", typ: "integer", desc: "Number of notes, oldest first. Default 100, maximum 100."},
				str("notes_after", "Cursor for more notes.")}, getWorkItem},
		{"list_work_items", "Lists or searches issues in a project, or in all projects of a group.",
			[]param{pURL, pProject, pGroup, enum("state", "Default all.", "opened", "closed", "all"), str("search", "Free-text search."),
				str("author_username", "Username of the author."), {name: "assignee_usernames", typ: "strings", desc: "Issues must be assigned to all of these."},
				{name: "label_name", typ: "strings", desc: "Issues must have all of these labels."}, {name: "milestone_title", typ: "strings", desc: "Issues in any of these milestones."},
				str("created_after", "ISO 8601 date or time."), str("created_before", "ISO 8601 date or time."),
				str("updated_after", "ISO 8601 date or time."), str("updated_before", "ISO 8601 date or time."),
				enum("sort", "Default CREATED_DESC.", "CREATED_DESC", "CREATED_ASC", "UPDATED_DESC", "UPDATED_ASC"), pFirst, pAfter}, listWorkItems},

		{"get_merge_request", "Returns one merge request, optionally with diffs, commits, notes, discussions, approvals or pipelines.",
			[]param{pURL, pProject, {name: "merge_request_iid", typ: "integer", desc: "Merge request number. Required without url."},
				{name: "include", typ: "strings", desc: "Extra data to return.", enum: []string{"diffs", "commits", "notes", "discussions", "approvals", "pipelines"}},
				enum("detail", "Diff detail. Default stats; full_patch returns patch text.", "none", "stats", "full_patch"),
				{name: "diffs_first", typ: "integer", desc: "Files per page. Default 20, maximum 100."}, str("diffs_after", "Cursor for more files."),
				{name: "commits_first", typ: "integer", desc: "Default 20, maximum 100."}, str("commits_after", "Cursor for more commits."),
				{name: "notes_first", typ: "integer", desc: "Default 100, maximum 100."}, str("notes_after", "Cursor for more notes."),
				{name: "pipelines_first", typ: "integer", desc: "Default 20, maximum 100."}, str("pipelines_after", "Cursor for more pipelines.")}, getMergeRequest},
		{"list_merge_requests", "Lists merge requests in a project, in a group, or across projects with scope.",
			[]param{pURL, pProject, pGroup, enum("scope", "Relative to you, across all projects. Omit url, project_id and group_id.", "created_by_me", "assigned_to_me", "review_requested"),
				enum("state", "Default all.", "opened", "closed", "merged", "all"), str("author_username", "Username of the author."), str("assignee_username", "Username of an assignee."),
				str("reviewer_username", "Username of a requested reviewer. Needs a project."), str("labels", "Comma-separated labels; all must match."), str("milestone", "Milestone title."),
				str("search", "Text in the title or description."), pFirst, pAfter}, listMergeRequests},
	}
}

func getProject(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	var r fjRepo
	if _, err := c.get(p.api(), nil, &r); err != nil {
		return nil, err
	}
	return r.gitlab(), nil
}

func listProjects(c *call) (any, error) {
	group, err := c.group()
	if err != nil {
		return nil, err
	}
	path, q := "/repos/search", url.Values{"sort": {"updated"}, "order": {"desc"}}
	if group != "" {
		q = nil
		if path, err = c.ownerPath(group); err != nil {
			return nil, err
		}
		path += "/repos"
	} else {
		var me fjUser
		if _, err := c.get("/user", nil, &me); err != nil {
			return nil, err
		}
		q.Set("uid", itoa(int(me.ID)))
		if s := c.str("search"); s != "" {
			q.Set("q", s)
			q.Set("includeDesc", "true")
		}
	}
	items, info, err := cursorList(c, path, q, func(r fjRepo) bool {
		archived := c.str("archived")
		if !bridgeAllows(r.FullName) || (archived == "only" && !r.Archived) || ((archived == "" || archived == "exclude") && r.Archived) {
			return false
		}
		if v := c.str("visibility"); v != "" && v != r.visibility() {
			return false
		}
		if s := c.str("search"); group != "" && s != "" && !containsFold(r.FullName, s) && !containsFold(r.Description, s) {
			return false
		}
		switch c.str("min_access_level") {
		case "developer":
			return r.Permissions.Push
		case "maintainer", "owner":
			return r.Permissions.Admin
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"projects": mapList(items, fjRepo.gitlab), "pageInfo": info}, nil
}

// ownerPath finds out whether a group name is an organization or a user.
func (c *call) ownerPath(name string) (string, error) {
	org := "/orgs/" + url.PathEscape(name)
	_, err := c.get(org, nil, &fjOrg{})
	if isStatus(err, 404) {
		user := "/users/" + url.PathEscape(name)
		if _, err := c.get(user, nil, &fjUser{}); err != nil {
			return "", err
		}
		return user, nil
	}
	return org, err
}

func getGroup(c *call) (any, error) {
	g, err := c.group()
	if err != nil {
		return nil, err
	}
	if g == "" {
		return nil, herr(400, "provide group_id or a group url")
	}
	var o fjOrg
	if _, err := c.get("/orgs/"+url.PathEscape(g), nil, &o); err != nil {
		return nil, err
	}
	return o.gitlab(), nil
}

func listGroups(c *call) (any, error) {
	items, info, err := cursorList(c, "/user/orgs", nil, func(o fjOrg) bool {
		s, v := c.str("search"), c.str("visibility")
		return (s == "" || containsFold(o.Name, s) || containsFold(o.FullName, s)) && (v == "" || v == o.visibility())
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"groups": mapList(items, fjOrg.gitlab), "pageInfo": info}, nil
}

func getUser(c *call) (any, error) {
	given := 0
	for _, ok := range []bool{c.str("username") != "", c.has("id"), c.flag("me")} {
		if ok {
			given++
		}
	}
	if given != 1 {
		return nil, herr(400, "provide exactly one of username, id or me")
	}
	var u fjUser
	switch {
	case c.flag("me"):
		if _, err := c.get("/user", nil, &u); err != nil {
			return nil, err
		}
	case c.has("id"):
		id := c.num("id", 0, 1<<53)
		var found listBody[fjUser]
		if _, err := c.get("/users/search", url.Values{"uid": {itoa(id)}}, &found); err != nil {
			return nil, err
		}
		if id == 0 || len(found) != 1 || found[0].ID != int64(id) { // uid=0 means "no filter"
			return nil, herr(404, "404 User Not Found")
		}
		u = found[0]
	default:
		if !cleanName(c.str("username")) {
			return nil, herr(404, "404 User Not Found")
		}
		if _, err := c.get("/users/"+url.PathEscape(c.str("username")), nil, &u); err != nil {
			return nil, err
		}
	}
	return u.gitlab(), nil
}

func (u fjUser) gitlab() map[string]any {
	state := "active"
	if u.Prohibit {
		state = "blocked"
	}
	return map[string]any{"id": u.ID, "username": u.Login, "name": firstNonEmpty(u.FullName, u.Login), "state": state, "web_url": u.HTMLURL}
}

func listMilestones(c *call) (any, error) {
	p, _, err := c.project()
	if err != nil {
		return nil, err
	}
	q := url.Values{"state": {fjState(c.str("state"))}}
	items, info, err := cursorList(c, p.api()+"/milestones", q, func(m fjMilestone) bool {
		return containsFold(m.Title, c.str("search"))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"milestones": mapList(items, fjMilestone.gitlab), "pageInfo": info}, nil
}

func (m fjMilestone) gitlab() map[string]any {
	state := m.State
	if state == "open" {
		state = "active"
	}
	return map[string]any{
		"id": m.ID, "title": m.Title, "description": m.Description, "state": state, "dueDate": orNull(m.DueOn),
		"createdAt": orNull(m.CreatedAt), "stats": map[string]int{"openIssuesCount": m.OpenIssues, "closedIssuesCount": m.ClosedIssues},
	}
}

func searchLabels(c *call) (any, error) {
	if c.has("project_id") == c.has("group_id") {
		return nil, herr(400, "provide exactly one of project_id or group_id")
	}
	keep := func(l fjLabel) bool {
		terms := c.strs("search")
		for _, t := range terms {
			if containsFold(l.Name, t) {
				return true
			}
		}
		return len(terms) == 0
	}
	var labels []fjLabel
	group, err := c.group()
	if err != nil {
		return nil, err
	}
	if group == "" {
		p, _, err := c.project()
		if err != nil {
			return nil, err
		}
		if labels, _, err = collect(c, p.api()+"/labels", nil, 1000, "", keep); err != nil {
			return nil, err
		}
		group = p.owner
	}
	orgLabels, _, err := collect(c, "/orgs/"+url.PathEscape(group)+"/labels", nil, 1000, "", keep)
	// A project owned by a user has no organization labels.
	if err != nil && !(c.has("project_id") && (isStatus(err, 404) || isStatus(err, 403))) {
		return nil, err
	}
	labels = append(labels, orgLabels...)
	return map[string]any{"labels": mapList(labels, func(l fjLabel) map[string]any {
		return map[string]any{"id": l.ID, "title": l.Name, "color": "#" + strings.TrimPrefix(l.Color, "#"), "description": l.Description}
	})}, nil
}

func search(c *call) (any, error) {
	scope, term := c.str("scope"), c.str("search")
	if c.has("project_id") && c.has("group_id") {
		return nil, herr(400, "provide project_id or group_id, not both")
	}
	if c.has("state") && (scope == "projects" || scope == "users" || scope == "milestones") {
		return nil, herr(400, "state does not apply to scope %q", scope)
	}
	group, err := c.group()
	if err != nil {
		return nil, err
	}
	var p project
	if c.has("project_id") {
		if p, _, err = c.project(); err != nil {
			return nil, err
		}
	}
	reply := func(items []map[string]any, meta map[string]any, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items, "metadata": meta}, nil
	}

	switch scope {
	case "projects":
		if p.repo != "" {
			return nil, herr(400, "scope projects can't be combined with project_id")
		}
		items, meta, err := pageList(c, "/repos/search", url.Values{"q": {term}, "includeDesc": {"true"}}, func(r fjRepo) bool {
			owner, _, _ := strings.Cut(r.FullName, "/")
			return bridgeAllows(r.FullName) && (group == "" || strings.EqualFold(owner, group))
		})
		return reply(mapList(items, fjRepo.gitlab), meta, err)
	case "users":
		if p.repo != "" || group != "" {
			return nil, herr(400, "scope users searches the whole server; omit project_id and group_id")
		}
		items, meta, err := pageList[fjUser](c, "/users/search", url.Values{"q": {term}}, nil)
		return reply(mapList(items, fjUser.gitlab), meta, err)
	case "milestones":
		if p.repo == "" {
			return nil, herr(400, "scope milestones needs project_id")
		}
		items, meta, err := pageList(c, p.api()+"/milestones", url.Values{"state": {"all"}}, func(m fjMilestone) bool { return containsFold(m.Title, term) })
		return reply(mapList(items, fjMilestone.gitlab), meta, err)
	case "issues", "work_items", "merge_requests":
		state := c.str("state")
		q := url.Values{"q": {term}, "type": {"issues"}, "state": {fjState(state)}}
		if scope == "merge_requests" {
			q.Set("type", "pulls")
		} else if state == "merged" {
			return nil, herr(400, "state merged applies to merge_requests only")
		}
		path := "/repos/issues/search"
		if p.repo != "" {
			path = p.api() + "/issues"
		} else if group != "" {
			q.Set("owner", group)
		}
		items, meta, err := pageList(c, path, q, issueFilter(p, state))
		return reply(mapList(items, func(i fjIssue) map[string]any { return i.compact(p.full()) }), meta, err)
	}
	return nil, errors.New("unreachable scope " + scope)
}

// issueFilter applies BRIDGE_ALLOWED_REPOS and GitLab's split between closed and merged.
func issueFilter(p project, state string) func(fjIssue) bool {
	return func(i fjIssue) bool {
		if p.repo == "" && (i.Repository == nil || !bridgeAllows(i.Repository.FullName)) {
			return false
		}
		merged := i.PullRequest != nil && i.PullRequest.Merged
		return !(state == "merged" && !merged) && !(state == "closed" && merged)
	}
}
