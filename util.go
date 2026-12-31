package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

func trimSlash(s string) string { return strings.TrimRight(s, "/") }
func list(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}
func encodePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}
func repoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }
func herr(status int, format string, a ...any) error {
	return &httpError{status, fmt.Sprintf(format, a...)}
}

// marshal encodes JSON without escaping <, > and & (matches JSON.stringify).
func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func itoa(n int) string { return strconv.Itoa(n) }
