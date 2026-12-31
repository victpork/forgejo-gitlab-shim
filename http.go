package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ---------- HTTP plumbing ----------

func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cfg.maxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return herr(413, "request body larger than %d bytes", cfg.maxBodyBytes)
		}
		return err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return herr(400, "invalid JSON body")
	}
	return nil
}

func corsHeaders(r *http.Request) map[string]string {
	origin := r.Header.Get("Origin")
	if origin == "" || len(cfg.allowedOrigins) == 0 {
		return nil
	}
	if !slices.Contains(cfg.allowedOrigins, "*") && !slices.Contains(cfg.allowedOrigins, origin) {
		return nil
	}
	return map[string]string{
		"Access-Control-Allow-Origin":  origin,
		"Access-Control-Allow-Methods": "GET, POST, OPTIONS",
		"Access-Control-Allow-Headers": "authorization, private-token, content-type",
		"Access-Control-Max-Age":       "600",
		"Vary":                         "Origin",
	}
}

func writeHead(w http.ResponseWriter, status int, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(status)
}

func sendJSON(w http.ResponseWriter, status int, body any, headers map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	writeHead(w, status, headers)
	w.Write(marshal(body))
}

var (
	filesRe   = regexp.MustCompile(`^/api/v4/projects/([^/]+)/repository/files/([^/]+)$`)
	commitsRe = regexp.MustCompile(`^/api/v4/projects/([^/]+)/repository/commits$`)
)

func handle(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	// Keep the raw (still-encoded) path: GitLab encodes "/" inside ids and file paths as %2F.
	rawPath, _, _ := strings.Cut(r.RequestURI, "?")
	if rawPath == "" {
		rawPath = "/"
	}
	status := route(w, r, rawPath, corsHeaders(r))
	if cfg.logRequests {
		fmt.Printf("%s %s %d %dms\n", r.Method, rawPath, status, time.Since(started).Milliseconds())
	}
}

func route(w http.ResponseWriter, r *http.Request, rawPath string, cors map[string]string) int {
	status, err := dispatch(w, r, rawPath, cors)
	if err == nil {
		return status
	}
	var he *httpError
	msg := err.Error()
	if errors.As(err, &he) {
		status = he.status
	} else {
		status = 502
		fmt.Fprintln(os.Stderr, err)
		msg = "upstream request failed" // don't leak internal addresses to the browser
	}
	sendJSON(w, status, map[string]string{"message": msg}, cors)
	return status
}

func dispatch(w http.ResponseWriter, r *http.Request, rawPath string, cors map[string]string) (int, error) {
	if r.Method == http.MethodOptions {
		writeHead(w, 204, cors)
		return 204, nil
	}
	if rawPath == "/healthz" {
		sendJSON(w, 200, map[string]bool{"ok": true}, cors)
		return 200, nil
	}
	if r.Method == http.MethodGet {
		if m := filesRe.FindStringSubmatch(rawPath); m != nil {
			body, err := handleGetFile(r, m[1], m[2])
			if err != nil {
				return 0, err
			}
			sendJSON(w, 200, body, cors)
			return 200, nil
		}
	}
	if r.Method == http.MethodPost {
		if m := commitsRe.FindStringSubmatch(rawPath); m != nil {
			body, err := handleCommit(w, r, m[1])
			if err != nil {
				return 0, err
			}
			sendJSON(w, 201, body, cors)
			return 201, nil
		}
	}
	if strings.HasPrefix(rawPath, "/api/") {
		return 0, herr(404, "404 Not Found (shim does not implement %s %s)", r.Method, rawPath)
	}
	if r.Method == http.MethodGet {
		search := ""
		if r.URL.RawQuery != "" {
			search = "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", webRedirect(rawPath, search))
		w.WriteHeader(302)
		return 302, nil
	}
	return 0, herr(405, "method not allowed")
}
