package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// ---------- Forgejo client ----------

var authRe = regexp.MustCompile(`(?i)^(?:bearer|token)\s+(.+)$`)

// Studio sends `PRIVATE-TOKEN: glpat-...` or `Authorization: Bearer <token>`.
// Forgejo wants `Authorization: token <token>`.
func forgejoAuth(r *http.Request) (string, error) {
	if priv := r.Header.Get("Private-Token"); priv != "" {
		return "token " + priv, nil
	}
	if m := authRe.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		return "token " + m[1], nil
	}
	return "", herr(401, "401 Unauthorized")
}

type forgejoResp struct {
	status int
	body   []byte
	header http.Header
}

func (r forgejoResp) ok() bool { return r.status >= 200 && r.status < 300 }

func forgejo(ctx context.Context, auth, method, path string, payload any) (forgejoResp, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(marshal(payload))
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.forgejoURL+"/api/v1"+path, body)
	if err != nil {
		return forgejoResp{}, err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return forgejoResp{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return forgejoResp{}, err
	}
	return forgejoResp{res.StatusCode, b, res.Header}, nil
}

func forgejoError(r forgejoResp, context string) error {
	var d struct {
		Message string   `json:"message"`
		Errors  []string `json:"errors"`
	}
	msg := ""
	if err := json.Unmarshal(r.body, &d); err != nil {
		msg = string(r.body)
	} else if d.Message != "" {
		msg = d.Message
	} else if len(d.Errors) > 0 {
		msg = strings.Join(d.Errors, ", ")
	}
	if msg == "" {
		msg = fmt.Sprintf("Forgejo returned %d", r.status)
	}
	// GitLab-ish status codes; Studio only special-cases 404.
	status := 502
	if slices.Contains([]int{400, 401, 403, 404, 409, 422}, r.status) {
		status = r.status
	}
	return herr(status, "%s: %s", context, msg)
}

type contentsEntry struct {
	Type          string `json:"type"`
	Name          string `json:"name"`
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	Content       string `json:"content"`
	SHA           string `json:"sha"`
	LastCommitSHA string `json:"last_commit_sha"`
}

// getFile returns the Forgejo contents entry for a file, or nil if it doesn't exist / isn't a file.
func getFile(ctx context.Context, auth, owner, repo, path, ref string) (*contentsEntry, error) {
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	r, err := forgejo(ctx, auth, "GET", repoPath(owner, repo)+"/contents/"+encodePath(path)+q, nil)
	if err != nil {
		return nil, err
	}
	if r.status == 404 {
		return nil, nil
	}
	if !r.ok() {
		return nil, forgejoError(r, "read "+path)
	}
	if b := bytes.TrimSpace(r.body); len(b) > 0 && b[0] == '[' {
		return nil, nil // directory listing
	}
	var f contentsEntry
	if err := json.Unmarshal(r.body, &f); err != nil {
		return nil, fmt.Errorf("read %s: bad Forgejo response: %w", path, err)
	}
	if f.Type != "file" {
		return nil, nil // symlink, submodule
	}
	return &f, nil
}
