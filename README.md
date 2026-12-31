# forgejo-gitlab-shim

Lets **Nuxt Studio** publish to a **Forgejo** repo. Studio is set up as if it were talking to a self-hosted GitLab; this shim answers the two GitLab API calls Studio makes and translates them to Forgejo.

| Studio (GitLab API) | Shim → Forgejo |
|---|---|
| `GET /api/v4/projects/:id/repository/files/:path?ref=` | `GET /api/v1/repos/{owner}/{repo}/contents/{path}?ref=` |
| `POST /api/v4/projects/:id/repository/commits` | `POST /api/v1/repos/{owner}/{repo}/contents` (looks up each file's sha first) |
| Links: `/-/commit/…`, `/-/tree/…`, `/-/blob/…` | 302 redirect to Forgejo's UI |

It can also serve a **read-only bridge for Claude's GitLab connector**, on a separate port and off by default: see [Claude connector](#claude-connector-read-only).

Go, standard library only. The Docker image is a static binary on distroless (a few MB, ~10 MB RAM). Written against nuxt-studio 1.8.2.

To run it without Docker: `go build -o shim . && FORGEJO_URL=http://forgejo:3000 ./shim`.

## 1. Forgejo: create a token

Create an access token for the account Studio commits with (User settings → Applications) with the **write:repository** scope. Commits are made by this account, and the commit *author* is set to the Studio editor's name and email.

## 2. Run the shim

Copy this folder next to your Forgejo `compose.yaml`, then add the service from `compose.snippet.yaml` and adjust:

- `FORGEJO_URL` – how the shim reaches Forgejo on the Docker network (e.g. `http://forgejo:3000`)
- `FORGEJO_PUBLIC_URL` – `https://your-forgejo-host.com`
- `ALLOWED_ORIGINS` – the origin of your Nuxt site (Studio calls the shim **from the editor's browser**, so CORS is required)
- `ALLOWED_REPOS` – optional, e.g. `kit/site`
- `ALLOWED_BRANCHES` – branches commits may go to, comma-separated (default `main`)
- `ALLOWED_PATHS` – directories commits may change, comma-separated (default `content/`)
- `COMMITTER_NAME`, `COMMITTER_EMAIL` – required: the git committer of every commit (the bot account, e.g. `content-bot`)

```sh
docker compose up -d --build forgejo-gitlab-shim
```

## 3. Cloudflare Tunnel

Add a public hostname, e.g. `studio-git.com` → `http://forgejo-gitlab-shim:8080`.
If you use Cloudflare Access, don't put this hostname behind it (or bypass `/api/v4/*`): the browser's API calls can't complete an Access login.

## 4. Nuxt config

```ts
// nuxt.config.ts
export default defineNuxtConfig({
  modules: ['@nuxt/content', 'nuxt-studio'],
  studio: {
    repository: {
      provider: 'gitlab',
      owner: 'kit',          // Forgejo user or org
      repo: 'site',
      branch: 'main',
      instanceUrl: 'https://studio-git.com', // the shim, NOT Forgejo
    },
  },
})
```

```sh
# .env on the server running the Nuxt site
NUXT_STUDIO_GIT_GITLAB_TOKEN=<forgejo token from step 1>

# Log in with Google (or use the SSO option) — NOT GitLab OAuth, the shim doesn't fake OAuth
NUXT_STUDIO_AUTH_GOOGLE_CLIENT_ID=...
NUXT_STUDIO_AUTH_GOOGLE_CLIENT_SECRET=...
NUXT_STUDIO_AUTH_GOOGLE_MODERATORS=you@example.com
```

Don't set the `NUXT_STUDIO_AUTH_GITLAB_*` variables.

Studio needs the site deployed with a server (SSR), and your CI must rebuild on pushes to `branch` for published changes to go live.

## Claude connector (read-only)

Claude's GitLab connector talks to the MCP server built into GitLab (`/api/v4/mcp`). The bridge serves the same endpoint on top of Forgejo, with 21 of GitLab's read tools: projects, groups, users, labels, milestones, search, branches, files, commits, tags, releases, issues and merge requests. It only sends `GET` requests to Forgejo.

It listens on its own port, because Studio's token is visible to every editor and must not reach these endpoints. Give it its own hostname, and don't put that hostname behind Cloudflare Access.

| Variable | |
|---|---|
| `BRIDGE_PORT` | Turns the bridge on, e.g. `8081` |
| `BRIDGE_PUBLIC_URL` | Required with it: the bridge's public address, e.g. `https://gitlab-bridge.example.com` |
| `BRIDGE_ALLOWED_REPOS` | Optional, e.g. `kit/site,kit/docs`. Default: every repo the signed-in person can see |

`FORGEJO_PUBLIC_URL` must be Forgejo's own `ROOT_URL`, reachable from the internet, because people sign in there.

**Claude on the web, desktop and mobile**

1. In Forgejo, go to Settings → Applications and create an OAuth2 application with the redirect URI `https://claude.ai/api/mcp/auth_callback`.
2. In Claude, add a custom connector with the URL `https://gitlab-bridge.example.com/api/v4/mcp`, and enter the client ID and secret under the advanced settings.
3. Select Connect and sign in to Forgejo.

**Claude Code**, with a Forgejo access token that has the read scopes for repository, issue, organization and user:

```sh
claude mcp add --transport http forgejo https://gitlab-bridge.example.com/api/v4/mcp --header "Authorization: Bearer <forgejo token>"
```

- Each request carries the person's own Forgejo token. The bridge stores no tokens, and Forgejo decides what the person can see.
- Forgejo has no OAuth scopes, so the token Claude holds after signing in could do anything that person can do if it were sent to Forgejo directly. The bridge itself only reads.
- A filter that Forgejo can't apply is refused with an error, never ignored. There is no code search, because Forgejo's API has none.

## Behaviour notes

- **Content gate.** The token reaches every editor's browser, so the shim limits what it can do. A commit is refused whole (403, nothing written) if its branch isn't in `ALLOWED_BRANCHES` or any path isn't a clean relative path under `ALLOWED_PATHS`. Paths with `..`, `.`, empty segments, a leading `/`, backslashes, control characters or `.git` are refused as given, before any normalisation. Studio uploads media to `public/`, so with the default those uploads are refused; widening `ALLOWED_PATHS` widens what a leaked token can change.
- **Committer.** The commit author is the editor's name and email from Studio. The committer is always `COMMITTER_NAME <COMMITTER_EMAIL>`, whatever the request says.
- **Upserts.** A create for a file that already exists becomes an update, and vice versa; deleting a file that's already gone is skipped. This keeps a stale draft from blocking a publish.
- **The token reaches the browser.** This is how Studio's GitHub and GitLab providers work too. Scope the token to the content repo (a dedicated Forgejo user with access to just that repo is ideal).
- **Upgrades.** If a future Studio release calls other GitLab endpoints, the shim returns `404 … shim does not implement …` and logs it. Pin `nuxt-studio` and check `src/app/src/utils/providers/gitlab.ts` before upgrading.
- Forgejo numeric project IDs and nested groups aren't supported. Studio always sends `owner/repo`, so this doesn't come up.

## Tests

End-to-end tests run a Go port of Studio's GitLab provider against the shim and a mock Forgejo backed by a real git repo. The mock enforces Forgejo's rules: token auth, sha required for update/delete, create fails if the file exists. Each test gets a fresh repo; nothing listens on fixed ports.

```sh
go test ./...   # needs git on PATH
```

The bridge's tests use a stub Forgejo. To also check every request and field name against your server's real API description:

```sh
curl -o /tmp/swagger.json https://your-forgejo-host.com/swagger.v1.json
FORGEJO_SWAGGER=/tmp/swagger.json go test ./...
```

The client in [main_test.go](main_test.go) mirrors `src/app/src/utils/providers/gitlab.ts` from nuxt-studio 1.8.2. When upgrading Studio, diff that file against the client.
