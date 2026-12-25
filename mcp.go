package main

// GitLab's MCP server (POST /api/v4/mcp) on top of Forgejo, for clients such as Claude's
// GitLab connector. Reference: https://docs.gitlab.com/user/model_context_protocol/mcp_server/
//
// Stateless: every request carries the person's own Forgejo token, which is passed to Forgejo
// and never stored, so Forgejo decides what they can see. Every tool here only reads.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

const mcpPath = "/api/v4/mcp"

// MCP revisions that start with "initialize". Newer clients fall back to these (see handleMCP).
var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

func handleBridge(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: 200}
	routeBridge(rec, r)
	if cfg.logRequests {
		fmt.Printf("bridge %s %s %d %dms\n", r.Method, r.URL.Path, rec.status, time.Since(started).Milliseconds())
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func routeBridge(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		sendJSON(w, 200, map[string]bool{"ok": true}, nil)
	case mcpPath:
		handleMCP(w, r)
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource" + mcpPath:
		// RFC 9728: tells the client to sign in at Forgejo.
		sendJSON(w, 200, map[string]any{
			"resource":                 cfg.bridgeURL + mcpPath,
			"resource_name":            "Forgejo (GitLab bridge)",
			"authorization_servers":    []string{cfg.forgejoPublicURL},
			"bearer_methods_supported": []string{"header"},
		}, nil)
	default:
		sendJSON(w, 404, map[string]string{"message": "404 Not Found (bridge does not implement " + r.Method + " " + r.URL.Path + ")"}, nil)
	}
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+cfg.bridgeURL+`/.well-known/oauth-protected-resource`+mcpPath+`"`)
	sendJSON(w, 401, map[string]string{"message": "401 Unauthorized"}, nil)
}

func handleMCP(w http.ResponseWriter, r *http.Request) {
	// The MCP spec requires refusing foreign browser origins (DNS rebinding).
	if o := r.Header.Get("Origin"); o != "" && o != originOf(cfg.bridgeURL) {
		sendJSON(w, 403, map[string]string{"message": "origin not allowed"}, nil)
		return
	}
	auth, err := forgejoAuth(r)
	if err != nil {
		unauthorized(w)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		sendJSON(w, 405, map[string]string{"message": "method not allowed"}, nil)
		return
	}
	// A client on a newer revision tries that first. A 400 without a JSON-RPC body is the
	// signal the spec defines for "fall back to initialize".
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !slices.Contains(mcpVersions, v) {
		w.WriteHeader(400)
		return
	}

	var raw json.RawMessage
	if err := readJSON(w, r, &raw); err != nil {
		var he *httpError
		if errors.As(err, &he) && he.status == 413 {
			sendJSON(w, 413, map[string]string{"message": he.msg}, nil)
			return
		}
		rpcError(w, 400, nil, -32700, "parse error")
		return
	}
	var req rpcRequest
	if b := bytes.TrimSpace(raw); len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &req) != nil || req.Method == "" {
		rpcError(w, 400, nil, -32600, "expected a single JSON-RPC request")
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" { // notification
		w.WriteHeader(202)
		return
	}

	result, err := dispatchMCP(r.Context(), auth, req)
	var he *httpError
	var pe *paramError
	switch {
	case err == nil:
		sendJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}, nil)
	case errors.As(err, &he) && he.status == 401:
		unauthorized(w) // expired or revoked token: the client refreshes it
	case errors.As(err, &pe):
		rpcError(w, 200, req.ID, pe.code, pe.msg)
	default:
		fmt.Fprintln(os.Stderr, err)
		rpcError(w, 200, req.ID, -32603, "upstream request failed")
	}
}

func rpcError(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	sendJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}}, nil)
}

// paramError is a JSON-RPC protocol error, as opposed to a tool that ran and failed.
type paramError struct {
	code int
	msg  string
}

func (e *paramError) Error() string { return e.msg }

func dispatchMCP(ctx context.Context, auth string, req rpcRequest) (any, error) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		// Check the token now, so a bad one leads to sign-in rather than to failing tools.
		c := &call{ctx: ctx, auth: auth}
		if _, err := c.get("/user", nil, &fjUser{}); err != nil {
			var he *httpError
			if !errors.As(err, &he) || he.status == 401 {
				return nil, err
			}
			// 403: a token without the user scope can still read repositories.
			if he.status != 403 {
				return nil, &paramError{-32603, he.msg}
			}
		}
		v := mcpVersions[0]
		if slices.Contains(mcpVersions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "forgejo-gitlab-bridge", "version": bridgeVersion},
			"instructions": "This is a Forgejo server presented through GitLab's tools. Projects are Forgejo repositories (\"owner/repo\"), " +
				"groups are organizations without subgroups, merge requests are pull requests and pipelines are Actions runs. All tools are read-only.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		out := make([]any, len(tools))
		for i, t := range tools {
			out[i] = t.definition()
		}
		return map[string]any{"tools": out}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &paramError{-32602, "invalid params"}
		}
		i := slices.IndexFunc(tools, func(t tool) bool { return t.name == p.Name })
		if i < 0 {
			return nil, &paramError{-32602, "unknown tool: " + p.Name}
		}
		return tools[i].call(ctx, auth, p.Arguments)
	}
	return nil, &paramError{-32601, "method not found: " + req.Method}
}

// ---------- tools ----------

type param struct {
	name, typ, desc string // typ: string, integer, boolean, strings (array of strings)
	required        bool
	enum            []string
}

type tool struct {
	name, desc string
	params     []param
	run        func(c *call) (any, error)
}

func (t tool) definition() map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, p := range t.params {
		s := map[string]any{"type": p.typ, "description": p.desc}
		if p.typ == "strings" {
			items := map[string]any{"type": "string"}
			if p.enum != nil {
				items["enum"] = p.enum
			}
			s["type"], s["items"] = "array", items
		} else if p.enum != nil {
			s["enum"] = p.enum
		}
		props[p.name] = s
		if p.required {
			required = append(required, p.name)
		}
	}
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return map[string]any{
		"name": t.name, "description": t.desc, "inputSchema": schema,
		"annotations": map[string]bool{"readOnlyHint": true, "destructiveHint": false},
	}
}

func (t tool) call(ctx context.Context, auth string, rawArgs json.RawMessage) (any, error) {
	c := &call{ctx: ctx, auth: auth}
	var err error
	if c.args, err = t.parseArgs(rawArgs); err == nil {
		var out any
		if out, err = t.run(c); err == nil {
			return map[string]any{
				"content":           []any{map[string]string{"type": "text", "text": string(marshal(out))}},
				"structuredContent": out,
				"isError":           false,
			}, nil
		}
	}
	var he *httpError
	if errors.As(err, &he) && he.status != 401 {
		// The model reads this text and can correct its call.
		return map[string]any{"content": []any{map[string]string{"type": "text", "text": he.msg}}, "isError": true}, nil
	}
	return nil, err
}

// parseArgs checks arguments against the tool's parameters. Unknown ones are refused, so a
// GitLab filter that Forgejo can't apply is never ignored silently.
func (t tool) parseArgs(raw json.RawMessage) (map[string]any, error) {
	in := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&in) != nil {
			return nil, herr(400, "arguments must be an object")
		}
	}
	out := map[string]any{}
	for k, v := range in {
		i := slices.IndexFunc(t.params, func(p param) bool { return p.name == k })
		if i < 0 {
			names := make([]string, len(t.params))
			for j, p := range t.params {
				names[j] = p.name
			}
			return nil, herr(400, "%s: parameter %q is not supported by this Forgejo bridge. Supported: %s", t.name, k, strings.Join(names, ", "))
		}
		if v == nil {
			continue
		}
		p := t.params[i]
		var ok bool
		switch p.typ {
		case "string":
			var s string
			if s, ok = v.(string); !ok {
				var n json.Number
				if n, ok = v.(json.Number); ok { // numeric project_id sent as a number
					s = n.String()
				}
			}
			out[k] = s
		case "integer":
			if n, isNum := v.(json.Number); isNum {
				if x, err := n.Int64(); err == nil && x >= 0 {
					out[k], ok = int(x), true
				}
			}
		case "boolean":
			out[k], ok = v.(bool)
		case "strings":
			var ss []string
			if one, isStr := v.(string); isStr {
				ss, ok = []string{one}, true
			} else if l, isList := v.([]any); isList {
				ok = true
				for _, x := range l {
					s, isStr := x.(string)
					ok = ok && isStr
					ss = append(ss, s)
				}
			}
			out[k] = ss
		}
		if !ok {
			return nil, herr(400, "%s: parameter %q must be of type %s", t.name, k, p.typ)
		}
		if p.enum != nil {
			vals, _ := out[k].([]string)
			if s, isStr := out[k].(string); isStr {
				vals = []string{s}
			}
			for _, s := range vals {
				if !slices.Contains(p.enum, s) {
					return nil, herr(400, "%s: %q is not supported for %q. Supported: %s", t.name, s, k, strings.Join(p.enum, ", "))
				}
			}
		}
	}
	for _, p := range t.params {
		if _, ok := out[p.name]; p.required && !ok {
			return nil, herr(400, "%s: parameter %q is required", t.name, p.name)
		}
	}
	return out, nil
}
