package main

// Issue (work item) and merge request tools.

import (
	"net/url"
	"slices"
	"strings"
)

func getWorkItem(c *call) (any, error) {
	p, iid, err := c.item("work_item_iid", "issues", "work_items")
	if err != nil {
		return nil, err
	}
	path := p.api() + "/issues/" + itoa(iid)
	var i fjIssue
	if _, err := c.get(path, nil, &i); err != nil {
		return nil, err
	}
	if i.PullRequest != nil {
		return nil, herr(404, "%s#%d is a merge request; use get_merge_request", p.full(), iid)
	}
	out := i.compact(p.full())
	out["description"], out["assignees"], out["milestone"] = i.Body, briefs(i.Assignees), i.Milestone.brief()
	out["dueDate"], out["closedAt"], out["discussionLocked"], out["userNotesCount"] = orNull(i.DueDate), orNull(i.ClosedAt), i.Locked, i.Comments
	for _, inc := range c.strs("include") {
		switch inc {
		case "notes":
			notes, err := c.comments(p, iid)
			if err != nil {
				return nil, err
			}
			items, info, err := window(notes, max(1, c.num("notes_first", 100, 100)), c.str("notes_after"))
			if err != nil {
				return nil, err
			}
			out["notes"] = map[string]any{"nodes": items, "pageInfo": info}
		case "related_merge_requests":
			type event struct {
				RefIssue *fjIssue `json:"ref_issue"`
			}
			seen := map[int64]bool{}
			events, next, err := collect(c, path+"/timeline", nil, 100, "", func(e event) bool {
				r := e.RefIssue
				if r == nil || r.PullRequest == nil || seen[r.ID] || (r.Repository != nil && !bridgeAllows(r.Repository.FullName)) {
					return false
				}
				seen[r.ID] = true
				return true
			})
			if err != nil {
				return nil, err
			}
			out["relatedMergeRequests"] = map[string]any{"nodes": mapList(events, func(e event) map[string]any { return e.RefIssue.compact(p.full()) }), "truncated": next != ""}
		}
	}
	return out, nil
}

// comments returns all plain comments of an issue or pull request, oldest first. Forgejo doesn't page them.
func (c *call) comments(p project, iid int) ([]map[string]any, error) {
	var list []fjComment
	if _, err := c.get(p.api()+"/issues/"+itoa(iid)+"/comments", nil, &list); err != nil {
		return nil, err
	}
	return mapList(list, fjComment.note), nil
}

func listWorkItems(c *call) (any, error) {
	p, group, err := c.projectOrGroup()
	if err != nil {
		return nil, err
	}
	if p.repo == "" && group == "" {
		return nil, herr(400, "provide exactly one of url, project_id or group_id")
	}
	state := c.str("state")
	q := url.Values{"type": {"issues"}, "state": {fjState(state)}}
	q.Set("sort", map[string]string{"": "latest", "CREATED_DESC": "latest", "CREATED_ASC": "oldest", "UPDATED_DESC": "recentupdate", "UPDATED_ASC": "leastupdate"}[c.str("sort")])
	path := "/repos/issues/search"
	if p.repo != "" {
		path = p.api() + "/issues"
	} else {
		q.Set("owner", group)
	}
	if s := c.str("search"); s != "" {
		q.Set("q", s)
	}
	// Narrow at Forgejo where it can, then apply GitLab's exact rules below.
	if l := c.strs("label_name"); len(l) > 0 {
		q.Set("labels", strings.Join(l, ","))
	}
	created, err := c.timeWindow("created_after", "created_before")
	if err != nil {
		return nil, err
	}
	updated, err := c.timeWindow("updated_after", "updated_before")
	if err != nil {
		return nil, err
	}
	allowed := issueFilter(p, state)
	items, info, err := cursorList(c, path, q, func(i fjIssue) bool {
		if i.PullRequest != nil || !allowed(i) || !created(i.CreatedAt) || !updated(i.UpdatedAt) || !hasLabels(i.Labels, c.strs("label_name")) {
			return false
		}
		if a := c.str("author_username"); a != "" && (i.User == nil || !strings.EqualFold(i.User.Login, a)) {
			return false
		}
		for _, a := range c.strs("assignee_usernames") {
			if !hasUser(i.Assignees, a) {
				return false
			}
		}
		ms := c.strs("milestone_title")
		return len(ms) == 0 || (i.Milestone != nil && slices.ContainsFunc(ms, func(m string) bool { return strings.EqualFold(m, i.Milestone.Title) }))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"workItems": mapList(items, func(i fjIssue) map[string]any { return i.compact(p.full()) }), "pageInfo": info}, nil
}

// projectOrGroup resolves url, project_id or group_id, of which at most one may be given.
func (c *call) projectOrGroup() (project, string, error) {
	n := 0
	for _, k := range []string{"url", "project_id", "group_id"} {
		if c.has(k) {
			n++
		}
	}
	if n > 1 {
		return project{}, "", herr(400, "provide only one of url, project_id or group_id")
	}
	if !c.has("project_id") {
		if g, err := c.group(); g != "" || err != nil || n == 0 {
			return project{}, g, err
		}
	}
	p, _, err := c.project()
	return p, "", err
}

func listMergeRequests(c *call) (any, error) {
	p, group, err := c.projectOrGroup()
	if err != nil {
		return nil, err
	}
	scope, state := c.str("scope"), c.str("state")
	if (scope != "") == (p.repo != "" || group != "") {
		return nil, herr(400, "provide one of url, project_id or group_id, or omit them and set scope")
	}
	var labels []string
	if l := c.str("labels"); l != "" {
		labels = strings.Split(l, ",")
	}
	match := func(user *fjUser, assignees []fjUser, have []fjLabel, m *fjMilestone, title, body string) bool {
		if a := c.str("author_username"); a != "" && (user == nil || !strings.EqualFold(user.Login, a)) {
			return false
		}
		if a := c.str("assignee_username"); a != "" && !hasUser(assignees, a) {
			return false
		}
		if t := c.str("milestone"); t != "" && (m == nil || !strings.EqualFold(m.Title, t)) {
			return false
		}
		s := c.str("search")
		return hasLabels(have, labels) && (containsFold(title, s) || containsFold(body, s))
	}

	if p.repo != "" {
		q := url.Values{"state": {fjState(state)}}
		if a := c.str("author_username"); a != "" {
			q.Set("poster", a)
		}
		items, info, err := cursorList(c, p.api()+"/pulls", q, func(r fjPull) bool {
			if (state == "merged" && !r.Merged) || (state == "closed" && r.Merged) {
				return false
			}
			if v := c.str("reviewer_username"); v != "" && !hasUser(r.Reviewers, v) {
				return false
			}
			return match(r.User, r.Assignees, r.Labels, r.Milestone, r.Title, r.Body)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"mergeRequests": mapList(items, func(r fjPull) map[string]any { return r.compact(p.full()) }), "pageInfo": info}, nil
	}

	// Across projects Forgejo only has the issue search, which knows no branches or reviewers.
	if c.has("reviewer_username") {
		return nil, herr(400, "reviewer_username needs a project; for your own reviews use scope=review_requested")
	}
	q := url.Values{"type": {"pulls"}, "state": {fjState(state)}}
	switch scope {
	case "created_by_me":
		q.Set("created", "true")
	case "assigned_to_me":
		q.Set("assigned", "true")
	case "review_requested":
		q.Set("review_requested", "true")
	default:
		q.Set("owner", group)
	}
	allowed := issueFilter(p, state)
	items, info, err := cursorList(c, "/repos/issues/search", q, func(i fjIssue) bool {
		return allowed(i) && match(i.User, i.Assignees, i.Labels, i.Milestone, i.Title, i.Body)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"mergeRequests": mapList(items, func(i fjIssue) map[string]any { return i.compact("") }), "pageInfo": info}, nil
}

func getMergeRequest(c *call) (any, error) {
	p, iid, err := c.item("merge_request_iid", "merge_requests", "pulls")
	if err != nil {
		return nil, err
	}
	path := p.api() + "/pulls/" + itoa(iid)
	var r fjPull
	if _, err := c.get(path, nil, &r); err != nil {
		return nil, err
	}
	out := r.compact(p.full())
	out["description"], out["diffHeadSha"], out["mergeBaseSha"] = r.Body, r.Head.SHA, r.MergeBase
	out["mergeable"], out["discussionLocked"], out["userNotesCount"] = r.Mergeable && r.State == "open", r.Locked, r.Comments
	out["mergeCommitSha"], out["mergeUser"], out["closedAt"] = orNull(r.MergeSHA), r.MergedBy.brief(), orNull(r.ClosedAt)
	out["diffStatsSummary"] = map[string]int{"additions": r.Additions, "deletions": r.Deletions, "fileCount": r.Changed}
	if r.Head.Repo != nil {
		out["sourceProjectPath"] = r.Head.Repo.FullName
	}

	inc := c.strs("include")
	if slices.Contains(inc, "diffs") {
		if out["diffs"], err = c.pullDiffs(path); err != nil {
			return nil, err
		}
	}
	if slices.Contains(inc, "commits") {
		items, next, err := collect[fjCommit](c, path+"/commits", url.Values{"verification": {"false"}, "files": {"false"}},
			max(1, c.num("commits_first", 20, 100)), c.str("commits_after"), nil)
		if err != nil {
			return nil, err
		}
		out["commits"] = map[string]any{"nodes": mapList(items, fjCommit.gitlab), "pageInfo": pageInfo(next)}
	}
	if slices.Contains(inc, "pipelines") {
		items, next, err := collect[fjRun](c, p.api()+"/actions/runs", url.Values{"head_sha": {r.Head.SHA}},
			max(1, c.num("pipelines_first", 20, 100)), c.str("pipelines_after"), nil)
		if err != nil {
			return nil, err
		}
		out["pipelines"] = map[string]any{"nodes": mapList(items, fjRun.gitlab), "pageInfo": pageInfo(next)}
	}
	if slices.Contains(inc, "notes") || slices.Contains(inc, "discussions") || slices.Contains(inc, "approvals") {
		if err := c.pullConversation(p, iid, inc, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type fjRun struct {
	ID         int64  `json:"id"`
	Index      int    `json:"index_in_repo"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Ref        string `json:"prettyref"`
	SHA        string `json:"commit_sha"`
	Event      string `json:"event"`
	WorkflowID string `json:"workflow_id"`
	HTMLURL    string `json:"html_url"`
	Created    string `json:"created"`
	Updated    string `json:"updated"`
}

func (r fjRun) gitlab() map[string]any {
	status := r.Status
	switch status {
	case "failure":
		status = "failed"
	case "cancelled":
		status = "canceled"
	case "waiting", "blocked", "unknown":
		status = "pending"
	}
	return map[string]any{"id": r.ID, "iid": r.Index, "name": r.Title, "status": status, "ref": r.Ref, "sha": r.SHA, "source": r.Event,
		"workflow": r.WorkflowID, "webUrl": r.HTMLURL, "createdAt": r.Created, "updatedAt": r.Updated}
}

func (c *call) pullDiffs(path string) (any, error) {
	first, after := max(1, c.num("diffs_first", 20, 100)), c.str("diffs_after")
	switch c.str("detail") {
	case "none":
		return map[string]any{"nodes": []any{}}, nil // totals are in diffStatsSummary
	case "full_patch":
		var text string
		if _, err := c.get(path+".diff", nil, &text); err != nil {
			return nil, err
		}
		files, info, err := window(splitDiff(text), first, after)
		if err != nil {
			return nil, err
		}
		files, cut := capPatches(files)
		return map[string]any{"nodes": files, "pageInfo": info, "diffsOverflow": cut}, nil
	}
	type changed struct {
		Filename string `json:"filename"`
		Previous string `json:"previous_filename"`
		Status   string `json:"status"`
		Adds     int    `json:"additions"`
		Dels     int    `json:"deletions"`
	}
	items, next, err := collect[changed](c, path+"/files", nil, first, after, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"nodes": mapList(items, func(f changed) map[string]any {
		return map[string]any{"newPath": f.Filename, "oldPath": firstNonEmpty(f.Previous, f.Filename), "status": f.Status, "additions": f.Adds, "deletions": f.Dels}
	}), "pageInfo": pageInfo(next)}, nil
}

type filePatch struct {
	Path      string `json:"path"`
	Patch     string `json:"patch"`
	Truncated bool   `json:"truncated,omitempty"`
}

// splitDiff cuts a git diff into files. Content lines start with a space, + or -, so
// "diff --git " at the start of a line is always a file header.
func splitDiff(text string) []filePatch {
	var out []filePatch
	for i, part := range strings.Split("\n"+text, "\ndiff --git ") {
		if i == 0 {
			continue // before the first header
		}
		f := filePatch{Patch: "diff --git " + part}
		for _, line := range strings.Split(part, "\n") {
			if strings.HasPrefix(line, "@@") {
				break
			}
			for _, prefix := range []string{"+++ b/", "rename to ", "--- a/"} {
				if p, ok := strings.CutPrefix(line, prefix); ok && (f.Path == "" || prefix != "--- a/") {
					f.Path = strings.TrimRight(p, "\t")
				}
			}
		}
		if f.Path == "" { // binary, empty or mode-only: "a/<path> b/<path>"
			header, _, _ := strings.Cut(part, "\n")
			f.Path = strings.TrimPrefix(header[len(header)/2:], " b/")
		}
		out = append(out, f)
	}
	return out
}

const (
	maxPatchBytes   = 32 << 10
	maxPatchesBytes = 256 << 10
)

// capPatches keeps a reply at a size a model can take in, and marks what was cut.
func capPatches(files []filePatch) ([]filePatch, bool) {
	total, cut := 0, false
	out := make([]filePatch, len(files))
	for i, f := range files {
		if room := min(maxPatchBytes, maxPatchesBytes-total); len(f.Patch) > room {
			f.Patch, f.Truncated, cut = strings.ToValidUTF8(f.Patch[:room], ""), true, true
		}
		total += len(f.Patch)
		out[i] = f
	}
	return out, cut
}

// pullConversation fills notes, discussions and approvals from comments and reviews.
func (c *call) pullConversation(p project, iid int, inc []string, out map[string]any) error {
	type review struct {
		ID        int64   `json:"id"`
		User      *fjUser `json:"user"`
		State     string  `json:"state"`
		Body      string  `json:"body"`
		Dismissed bool    `json:"dismissed"`
		Stale     bool    `json:"stale"`
		Count     int     `json:"comments_count"`
		HTMLURL   string  `json:"html_url"`
		Submitted string  `json:"submitted_at"`
		Updated   string  `json:"updated_at"`
	}
	path := p.api() + "/pulls/" + itoa(iid) + "/reviews"
	reviews, next, err := collect[review](c, path, nil, 200, "", nil)
	if err != nil {
		return err
	}
	if next != "" {
		out["conversationTruncated"] = true
	}

	if slices.Contains(inc, "approvals") {
		latest := map[string]review{} // a later approval or rejection replaces an earlier one
		for _, r := range reviews {
			if r.User != nil && !r.Dismissed && (r.State == "APPROVED" || r.State == "REQUEST_CHANGES") {
				latest[r.User.Login] = r
			}
		}
		approved, changes := []any{}, []any{}
		for _, r := range reviews {
			if r.User == nil || latest[r.User.Login].ID != r.ID {
				continue
			}
			entry := map[string]any{"user": r.User.brief(), "stale": r.Stale, "submittedAt": r.Submitted}
			if r.State == "APPROVED" {
				approved = append(approved, entry)
			} else {
				changes = append(changes, entry)
			}
		}
		out["approvals"] = map[string]any{"approvedBy": approved, "changesRequestedBy": changes}
	}
	if !slices.Contains(inc, "notes") && !slices.Contains(inc, "discussions") {
		return nil
	}

	notes, err := c.comments(p, iid)
	if err != nil {
		return err
	}
	for _, r := range reviews {
		if r.State == "PENDING" {
			continue // the person's own unsent draft
		}
		if r.Body != "" {
			n := fjComment{ID: r.ID, Body: r.Body, User: r.User, HTMLURL: r.HTMLURL, CreatedAt: r.Submitted, UpdatedAt: r.Updated}.note()
			n["reviewState"], n["discussion"] = r.State, map[string]any{"id": "review-" + itoa(int(r.ID)), "resolvable": false, "resolved": false}
			notes = append(notes, n)
		}
		if r.Count == 0 {
			continue
		}
		var lines []struct {
			fjComment
			Path     string  `json:"path"`
			NewLine  int     `json:"position"`
			OldLine  int     `json:"original_position"`
			Resolver *fjUser `json:"resolver"`
		}
		if _, err := c.get(path+"/"+itoa(int(r.ID))+"/comments", nil, &lines); err != nil {
			return err
		}
		for _, l := range lines {
			n := l.note()
			pos := map[string]any{"newPath": l.Path, "newLine": nil, "oldLine": nil}
			if l.NewLine > 0 {
				pos["newLine"] = l.NewLine
			}
			if l.OldLine > 0 {
				pos["oldLine"] = l.OldLine
			}
			n["position"] = pos
			// Forgejo has no thread id: a thread is the comments of one review on one line.
			n["discussion"] = map[string]any{"id": "review-" + itoa(int(r.ID)) + ":" + l.Path + ":" + itoa(l.OldLine) + ":" + itoa(l.NewLine),
				"resolvable": true, "resolved": l.Resolver != nil}
			notes = append(notes, n)
		}
	}
	slices.SortStableFunc(notes, func(a, b map[string]any) int {
		return strings.Compare(a["createdAt"].(string), b["createdAt"].(string))
	})
	if slices.Contains(inc, "discussions") {
		var order []string
		threads := map[string]map[string]any{}
		for _, n := range notes {
			d := n["discussion"].(map[string]any)
			id := d["id"].(string)
			if threads[id] == nil {
				threads[id] = map[string]any{"id": id, "resolvable": d["resolvable"], "resolved": d["resolved"], "notes": []any{}}
				order = append(order, id)
			}
			threads[id]["notes"] = append(threads[id]["notes"].([]any), n)
		}
		nodes := make([]any, len(order))
		for i, id := range order {
			nodes[i] = threads[id]
		}
		out["discussions"] = map[string]any{"nodes": nodes}
	}
	if slices.Contains(inc, "notes") {
		items, info, err := window(notes, max(1, c.num("notes_first", 100, 100)), c.str("notes_after"))
		if err != nil {
			return err
		}
		out["notes"] = map[string]any{"nodes": items, "pageInfo": info}
	}
	return nil
}
