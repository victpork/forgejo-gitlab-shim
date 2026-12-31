// forgejo-gitlab-shim
// Answers GitLab clients and translates their calls to the Forgejo API.
//
// Studio listener (PORT), see studio.go:
//
//	GET  /api/v4/projects/:id/repository/files/:path?ref=   -> GET  /api/v1/repos/{o}/{r}/contents/{path}?ref=
//	POST /api/v4/projects/:id/repository/commits            -> POST /api/v1/repos/{o}/{r}/contents
//
// Web links Studio builds (/-/commit, /-/tree, /-/blob) are redirected to Forgejo's UI.
//
// Bridge listener (BRIDGE_PORT, off by default), see mcp.go:
//
//	POST /api/v4/mcp  GitLab's MCP server, read-only tools, used by Claude's GitLab connector
//
// Standard library only.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type config struct {
	port             string
	forgejoURL       string // where the shim reaches Forgejo, e.g. http://forgejo:3000
	forgejoPublicURL string // what browsers use, for redirects
	allowedOrigins   []string
	allowedRepos     []string // lower-cased "owner/repo"; empty = all
	allowedBranches  []string // commits are refused on any other branch
	allowedPaths     []string // commit paths must start with one of these ("content/")
	committer        identity // git committer of every commit (the bot account)
	maxBodyBytes     int64
	logRequests      bool

	bridgePort  string   // "" = bridge off
	bridgeURL   string   // public https URL of the bridge, no trailing slash
	bridgeRepos []string // lower-cased "owner/repo"; empty = everything the token can see
}

var (
	cfg    config
	client = &http.Client{Timeout: 5 * time.Minute}
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-healthcheck" {
		os.Exit(healthcheck())
	}
	cfg = loadConfig()

	// Studio and the bridge listen on separate ports, so each gets its own hostname. Studio's
	// token is visible to every editor; the bridge must not be reachable where Studio is.
	servers := []*http.Server{newServer(cfg.port, handle)}
	if cfg.bridgePort != "" {
		servers = append(servers, newServer(cfg.bridgePort, handleBridge))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, s := range servers {
			s.Shutdown(shutdownCtx)
		}
	}()

	fmt.Printf("forgejo-gitlab-shim listening on :%s -> %s\n", cfg.port, cfg.forgejoURL)
	if cfg.bridgePort != "" {
		fmt.Printf("bridge listening on :%s as %s\n", cfg.bridgePort, cfg.bridgeURL)
	}
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() { errs <- s.ListenAndServe() }()
	}
	for range servers {
		if err := <-errs; err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

func newServer(port string, h http.HandlerFunc) *http.Server {
	return &http.Server{
		Addr:              ":" + port,
		Handler:           h, // no ServeMux: it would clean/redirect encoded paths
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// healthcheck lets the container check itself without a shell or wget in the image.
func healthcheck() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	c := &http.Client{Timeout: 3 * time.Second}
	res, err := c.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func loadConfig() config {
	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
		os.Exit(1)
	}
	c := config{
		port:        envOr("PORT", "8080"),
		forgejoURL:  trimSlash(os.Getenv("FORGEJO_URL")),
		logRequests: os.Getenv("LOG_REQUESTS") != "false",
	}
	if c.forgejoURL == "" {
		fail("Missing required env var FORGEJO_URL")
	}
	c.forgejoPublicURL = trimSlash(envOr("FORGEJO_PUBLIC_URL", c.forgejoURL))
	c.allowedOrigins = list(os.Getenv("ALLOWED_ORIGINS"))
	for _, r := range list(os.Getenv("ALLOWED_REPOS")) {
		c.allowedRepos = append(c.allowedRepos, strings.ToLower(r))
	}
	c.allowedBranches = list(envOr("ALLOWED_BRANCHES", "main"))
	for _, p := range list(envOr("ALLOWED_PATHS", "content/")) {
		dir := strings.TrimSuffix(p, "/")
		if checkPath(dir) != nil {
			fail("ALLOWED_PATHS: %q is not a clean relative directory", p)
		}
		c.allowedPaths = append(c.allowedPaths, dir+"/")
	}
	c.committer = identity{os.Getenv("COMMITTER_NAME"), os.Getenv("COMMITTER_EMAIL")}
	if c.committer.Name == "" || c.committer.Email == "" {
		fail("Missing required env vars COMMITTER_NAME and COMMITTER_EMAIL (the bot account's git identity)")
	}
	mb, err := strconv.ParseFloat(envOr("MAX_BODY_MB", "25"), 64)
	if err != nil || mb <= 0 {
		fail("MAX_BODY_MB must be a positive number")
	}
	c.maxBodyBytes = int64(mb * 1024 * 1024)
	if _, err := strconv.Atoi(c.port); err != nil {
		fail("PORT must be a number")
	}
	if c.bridgePort = os.Getenv("BRIDGE_PORT"); c.bridgePort != "" {
		if _, err := strconv.Atoi(c.bridgePort); err != nil || c.bridgePort == c.port {
			fail("BRIDGE_PORT must be a number and different from PORT")
		}
		c.bridgeURL = trimSlash(os.Getenv("BRIDGE_PUBLIC_URL"))
		if u, err := url.Parse(c.bridgeURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			fail("BRIDGE_PUBLIC_URL is required with BRIDGE_PORT, e.g. https://gitlab-bridge.example.com")
		}
		for _, r := range list(os.Getenv("BRIDGE_ALLOWED_REPOS")) {
			c.bridgeRepos = append(c.bridgeRepos, strings.ToLower(r))
		}
	}
	return c
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
