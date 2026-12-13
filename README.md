# go-home-server

Shared foundation for my single-user apps. It exists so I stop re-solving the
same problems (auth, notifications, Postgres wiring, the embedded-SPA server) in
every new app.

This repo is **the Go module and nothing else** - the part that can physically be
an imported dependency. Apps `go get` it and pick up fixes with `go get -u`.

The layer you can't import - the Svelte SPA, the service worker, the PWA manifest
and iOS icons, the Vite/Tailwind config, the Dockerfile, the compose file, the
CI/CD workflows - belongs to each app, not here. Keeping it out is what makes
this repo a clean vendorable dependency.

What's here still can't silently rot: `examples/minimal` is a complete app
that CI compiles, and `internal/wiring` mounts every endpoint this module offers
onto one huma API so a cross-package break fails the build.

## Layout

```
go-home-server/
  config/            # env config (+ .env)
  db/                # pgx pool + goose migration runner
  migrations/        # shared migrations: users, sessions, push_subscriptions, api_tokens, files
  auth/              # opaque server-side sessions, cookies, middleware, huma handlers; opt-in API tokens (bearer auth)
  files/             # per-user file uploads: bytes on a mounted disk, metadata in Postgres
  notify/            # web push (VAPID) + subscription store
  server/            # chi + huma bootstrap, embedded-SPA serving, graceful shutdown
  apisec/            # the OpenAPI security requirements to put on an app's own operations
  apiclient/         # tiny bearer-token HTTP client for scripts and MCP tools
  llm/               # OpenAI / Anthropic / xAI / OpenRouter / LM Studio completions
  mcp/               # dual-mode (CLI + MCP-over-stdio) harness wrapping the Go MCP SDK
  cmd/vapid/         # generate a VAPID key pair for web push
  cmd/token/         # mint an API token over the app's own HTTP API
  examples/minimal/  # smallest complete app built on all of the above
  internal/wiring/   # test-only: every endpoint on one huma API
```

## What the foundation gives you

- **Auth** - register / login / logout / me, opaque session token hashed in
  Postgres, delivered as an httpOnly cookie. `auth.Middleware` resolves the user
  onto the request context; `auth.RequireUser` guards a handler. Registration is
  first-user-only by default (race-safe via a DB advisory lock); set
  `ALLOW_OPEN_REGISTRATION=true` for a multi-user app. An app can call
  `authSvc.RegistrationOpen(ctx)` to ask whether the built-in registration path
  is currently open; the answer is advisory because the handler re-checks under
  its transaction lock. A user carries an optional display `name` - accepted at
  registration, changed later with `PATCH /api/auth/me`, and `""` when unset, so
  an app can render it or fall back to the email without unwrapping a null.
  Sessions slide: every request that authenticates by
  cookie pushes the expiry 30 days out again, so a session dies after 30 days of
  *inactivity*, not 30 days after login. Only `/api` requests slide one, so an
  app whose pages never call the API won't keep a session alive.
- **Sign in with Google** (opt-in) - `authSvc.RegisterGoogle(api, cfg)` mounts a
  server-side OAuth 2.0 authorization code flow at `/api/auth/google/{start,callback}`
  that ends by setting the same session cookie the password login sets. One
  account, two doors: a Google sign-in is matched to an existing user by verified
  email, so whoever registered with a password can also click the button. See
  [Sign in with Google](#sign-in-with-google).
- **API tokens** (opt-in) - personal access tokens so scripts, cron jobs, or an
  MCP server can call the API with `Authorization: Bearer <token>` instead of a
  browser cookie. Pass `HumaConfig: authSvc.TokenHumaConfig` to `server.New`,
  then call `authSvc.RegisterTokens(api)` to mount `/api/tokens` (create / list /
  revoke). Only sha256(secret) is stored;
  the plaintext is shown once. A bearer request never falls back to the cookie,
  and token management itself is session-only, so a leaked token can't mint,
  list, or revoke tokens. Apps that omit this pair expose no token endpoints and
  ignore bearer credentials entirely. `cmd/token` mints one from a terminal so
  the first token doesn't need a browser - see [MCP servers](#mcp-servers).
- **File uploads** - `POST/GET/DELETE /api/files` for per-user files, with the
  bytes on a directory you bind-mount into the container and the metadata in
  Postgres. Photos are the motivating case: the download endpoint streams
  through `http.ServeContent`, so `<img src="/api/files/{id}">` gets Range and
  conditional requests for free. Responses are `private, no-cache` - they're
  per-user and deletable, and browser caches key on URL rather than session, so
  caching one hard would leave it readable after logging out; revalidation
  re-runs the ownership check and still answers 304. The stored
  filename never touches the path (a random key plus a sanitized extension
  does), the content type is sniffed from the bytes rather than trusted from the
  client, and anything that isn't obviously safe to render is served
  `Content-Disposition: attachment` so an uploaded `.html` can't become stored
  XSS on your origin. `UPLOAD_DIR` is required and must already exist - the app
  refuses to create it, so forgetting the bind mount is a startup crash instead
  of photos quietly written to a container layer that's discarded on the next
  deploy. `UPLOAD_MAX_BYTES` caps a single upload request body (25 MiB by
  default). Every image the server can decode - JPEG, PNG, GIF, WebP - also
  gets a 512 px JPEG thumbnail written beside it at upload time, served from
  `GET /api/files/{id}/thumbnail`, so a photo grid loads kilobytes instead of
  megabytes; `hasThumbnail` on the file tells the client which URL to use.
  HEIC and AVIF don't get one (decoding them needs cgo or a wasm blob, and
  neither belongs in a distroless image) and neither do files that were
  uploaded before this existed - both fall back to the original. There's no
  dedup or quota - the volume's size is the quota.

  App-owned avatar routes can return
  `filesSvc.ThumbnailResponse(ctx, ownerID, fileID)` directly from a
  humachi-backed huma handler. The app must authenticate the caller, authorize
  access, and select the specific permitted avatar before calling it; the helper
  checks file ownership, not the caller's sharing permissions. It returns
  `(*huma.StreamResponse, error)`: raw `files.ErrNotFound` for the wrong owner, a
  missing file, or no thumbnail; other errors report storage/database failures.
  A successful response owns an open file and closes it after streaming.

  `/api/files` stays owner-only and responses remain `private, no-cache`;
  authorization runs before revalidation. Thumbnails use file-specific ETags
  instead of `Last-Modified`, including the standard thumbnail route, so a
  stable avatar URL can switch to an older or same-second file without a false
  304. Date-only conditional thumbnail requests return the current bytes; ETag
  revalidation and ranges still work. Original downloads keep date-based
  revalidation unchanged.

- **Notifications** - store browser push subscriptions and send Web Push with
  VAPID. `notify.Send(ctx, userID, payload)` from anywhere. The frontend half
  (service worker + subscribe flow) is the app's to write; see
  [Browser web push](docs/web-push.md) for the minimal wiring.
- **Database** - a pgx pool and a goose migration runner. Shared migrations and
  app migrations track separate goose version tables, so both can number from
  00001 without colliding.
- **Server** - a chi router with a huma API (so handlers are typed and the
  OpenAPI spec is generated from Go), serving the embedded SPA with a deep-link
  fallback (and a JSON 404 for unknown `/api` paths), plus graceful shutdown.
  Set `server.Options.HealthCheck` (pass `pool.Ping`) to expose a
  `GET /healthz` readiness probe for uptime monitors and container healthchecks;
  it reports 200 when the check passes and 503 when it fails.
- **API security metadata** - `apisec.Public()`, `apisec.Session(api)`, and
  `apisec.User(api)` return the `Security:` requirement the foundation puts on
  its own operations, so an app route guarded by `auth.Middleware` +
  `auth.RequireUser` documents itself identically. `User` includes bearer only
  when API tokens are enabled, so the spec never references an undeclared
  scheme. See [The API-first loop](#the-api-first-loop).
- **LLM calls** - one small client for OpenAI, Anthropic, xAI, OpenRouter, and
  LM Studio. An app switches providers with a field on the request instead of
  separate HTTP clients. `llm.New(llm.ConfigFromEnv())`, then
  `client.Complete(ctx, llm.Request{...})`, or `client.Stream(...)` to relay
  text as it's generated. Set `Request.Schema` to get a JSON object back instead
  of prose. It owns transport only - prompts stay in the app. See
  [Calling an LLM](#calling-an-llm).
- **MCP server** - a `mcp` harness so every app can expose its data to Claude
  (or any MCP client) the same way. It wraps the official Go MCP SDK: an app
  registers tools as plain typed Go functions (`mcp.AddTool`), and the resulting
  binary is dual-mode - run it bare (or `serve`) to speak MCP over stdio to a
  desktop client, or use `list`/`call` to exercise tools from a shell. Install it
  wherever you like (`$HOME/.local/bin/<app>-mcp` is the convention
  `mcp.AppName` assumes); it reads `~/.config/<app>.json` for the app's URL and
  token (env vars still override).
  Tools are thin clients of the app's own HTTP API via the `apiclient` package
  (authed with a `/api/tokens` personal access token), so they reuse the app's
  auth, validation, and business logic instead of forking it - and never touch
  the database directly. The rule: an MCP tool never owns domain logic - if a
  tool needs new behavior, add or adjust the app's API first. See
  [MCP servers](#mcp-servers) for the config/Claude Desktop wiring.

## Use it

```bash
go get github.com/robert-crandall/go-home-server@latest
```

`examples/minimal/main.go` is a complete app in ~90 lines - config, migrations,
pool, auth, notifications, files, server - and CI compiles it, so it can't drift.
Copy it and start adding your own routes and migrations.

Web push needs a VAPID key pair:

```bash
go run github.com/robert-crandall/go-home-server/cmd/vapid@latest
```

`notify.NewService(pool, vapid)` keeps the default Web Push transport. To use
an isolated `*http.Client` (for example, with a test transport), opt in per service:

```go
nsvc, err := notify.NewServiceWithOptions(pool, vapid, notify.WithHTTPClient(client))
```

A nil client is ignored. Subscription validation still requires public HTTPS
endpoints, and the service still uses real storage, encryption, and VAPID signing.
Tests can use `https://push.example.invalid/...` with an injected transport;
there is no need to replace `http.DefaultTransport` or contact a push provider.

### App-owned invitations

An app can allow invited password signups without opening public registration.
Set `authSvc.RegisterInvitation` before serving requests:

```go
// Implement this in the app; the foundation owns no invitation or household tables.
func registerInvitation(ctx context.Context, tx pgx.Tx, user auth.User, token string) error
```

Assign that function to `authSvc.RegisterInvitation`. Clients send the optional
`invitation` field (at most 128 characters) to the existing
`POST /api/auth/register`, alongside `email`, `password`, and optional `name`.
The hook receives the inserted user, including the trimmed name. It must validate
and atomically consume the invitation and create the app's membership using
the supplied transaction. For example, `DELETE ... WHERE token_hash = ...
AND expires_at > now() RETURNING ...` lets only one signup consume a token.
Return a safe `huma.StatusError` for client-facing rejection, such as 403 for an
invalid invitation or 422 if the app requires a name.

The hook runs before the normal session is created. Any hook, session, or commit
failure rolls back the user and every app write in that transaction. Do not commit
or roll back the transaction from the hook, send invitations, or write files there:
external side effects do not roll back. Keep invitation storage and delivery in
the app. Google sign-in and `CreateUser` do not call this hook.

Omitted or empty invitations keep the first-user-only policy (or explicit
`OpenRegistration`). A supplied invitation always runs the hook, even with open
registration; without a hook, it is rejected with 403.
`RegistrationOpen` still describes **uninvited** registration, not link validity.

### Configuration

`config.Load` reads these from the environment (and an optional `.env` in the
working directory). It covers the app-server side only - `llm` reads its own
provider keys (see [Calling an LLM](#calling-an-llm)) and `apiclient` reads the
MCP settings (see [MCP servers](#mcp-servers)).

| Variable | Default | What it does |
|---|---|---|
| `DATABASE_URL` | *required* | Postgres connection string for `db.New`. |
| `ADDR` | `:8080` | Listen address for `server.Run`. |
| `APP_ENV` | `development` | `production` turns on secure cookies (`cfg.IsProduction()`). |
| `SESSION_SECRET` | *(empty)* | Read and exposed on `Config`, but **no foundation package uses it**. It's there for an app that wants signing/derivation material. Safe to leave unset. |
| `ALLOW_OPEN_REGISTRATION` | `false` | Exactly `true` lets anyone register; anything else means first account only. |
| `GOOGLE_CLIENT_ID` | *(empty)* | OAuth client ID for Sign in with Google. Empty means the app is password-only. |
| `GOOGLE_CLIENT_SECRET` | *(empty)* | OAuth client secret. Must pair with the ID. |
| `GOOGLE_REDIRECT_URL` | *(empty)* | Absolute callback URL, e.g. `https://app.example.com/api/auth/google/callback`. Must byte-match the Google console entry. |
| `VAPID_PUBLIC_KEY` | *(empty)* | Web push public key. Empty disables push. |
| `VAPID_PRIVATE_KEY` | *(empty)* | Web push private key. Must pair with the public one. |
| `VAPID_SUBJECT` | `mailto:admin@example.com` | `mailto:` or URL identifying the sender to the push service. |
| `UPLOAD_DIR` | *(empty)* | Directory for uploaded bytes. No default on purpose - see `files`. Required if you register the file routes; the directory must already exist. |
| `UPLOAD_MAX_BYTES` | *(unset)* | Cap on a single upload request body. Unset or `<= 0` means `files.DefaultMaxBytes` (25 MiB). |

The `mcp`/`apiclient` side reads `MCP_APP_URL` and `MCP_APP_TOKEN` (or
`~/.config/<app>.json`) - see [MCP servers](#mcp-servers). `llm.ConfigFromEnv`
reads `LLM_PROVIDER` and the per-provider key/model vars - see
[Calling an LLM](#calling-an-llm).

## Sign in with Google

Optional, and off unless you configure it. `RegisterGoogle` mounts two GET
endpoints that between them run a plain server-side OAuth 2.0 authorization code
flow and finish by setting the ordinary session cookie:

```go
if cfg.GoogleClientID != "" {
    if err := authSvc.RegisterGoogle(srv.API, auth.GoogleConfig{
        ClientID:     cfg.GoogleClientID,
        ClientSecret: cfg.GoogleClientSecret,
        RedirectURL:  cfg.GoogleRedirectURL,
        // SuccessPath: "/",      // where the browser lands, signed in
        // FailurePath: "/login", // ...and where it lands when it doesn't
    }); err != nil {
        log.Fatal(err)
    }
}
```

The SPA side is a link. There is no Google script tag, no client-side SDK:

```html
<a href="/api/auth/google/start">Sign in with Google</a>
```

Set the redirect URL to `https://your-app/api/auth/google/callback` in both the
env and the Google Cloud console - they have to match exactly. The client needs
the `openid` and `email` scopes, which the code requests for you; nothing here
wants a name or a picture.

### One account, two doors

A Google sign-in is matched to a user by **verified email**, case-insensitively.
That's what makes "log in with either" work with no linking step: the row that
`POST /api/auth/register` created is the row Google finds. There is no
`google_sub` column and no identities table.

### Who gets in

| Situation | What happens |
|---|---|
| An active user has that email | Signed in. Always. |
| No such user, `ALLOW_OPEN_REGISTRATION=true` | Account created, signed in. |
| No such user, registration closed (the default) | Bounced to `/login?error=registration_closed`. |

So by default you have to create the account first, and after that only that
person's Google account opens the door. Note that Google will **not** bootstrap
the very first account, even though `POST /api/auth/register` is first-user-open:
keeping that one door password-only guarantees the account a single-user app runs
on always has a password to fall back on if the Google client ever breaks.

There's no separate allowlist, on purpose. When `ALLOW_OPEN_REGISTRATION=true`,
`POST /api/auth/register` is already open to anyone who can reach it, so a
Google-only allowlist would gate one door while the other stayed open - security
that reads real and isn't. If you want "only these people can sign themselves
up", that belongs on registration generally, not on Google.

An account created *by* Google has no usable password: `users.password_hash`
stays `NOT NULL` and gets the hash of a random value that is generated at
signup and never stored, so password login fails for it exactly like a wrong
password does. There's no set-password endpoint in the foundation, so those
accounts are Google-only until an app adds one. That only comes up under
`ALLOW_OPEN_REGISTRATION=true`.

It also has no display name: the flow asks for `openid email` and not `profile`,
which would widen the consent screen for a cosmetic field. `PATCH /api/auth/me`
sets one after the fact.

### Failures

Everything that isn't infrastructure redirects to `FailurePath` with a fixed
`?error=` code - `oauth_denied`, `invalid_state`, `token_exchange_failed`,
`invalid_id_token`, `registration_closed`. Google's own error strings are never
passed through. A person halfway through a browser flow should land back on the
login screen, not on a page of `application/problem+json`.

### What it deliberately doesn't do

- **No JWKS client, no signature verification.** The ID token arrives in the body
  of a response to a request this process made, to a pinned HTTPS URL, with the
  client secret. TLS already answers "is this from Google", which is the
  exception [OIDC Core 3.1.3.7](https://openid.net/specs/openid-connect-core-1_0.html#IDTokenValidation)
  carves out. The claims are still checked: issuer, audience (that the token was
  minted for *this* client), expiry, and `email_verified`.
- **No PKCE.** This is a confidential client with a secret, so an intercepted
  authorization code can't be redeemed by whoever intercepted it, and the `state`
  cookie already covers callback CSRF.

## The API-first loop

The OpenAPI spec is the contract. `server.New` hands you `srv.API`, and
`srv.API.OpenAPI()` marshals the spec straight out of your Go handlers and types
- so if your frontend generates a typed client from that spec, the client can
never guess request/response shapes. Regenerating it and committing the result
is your app repo's job; this module just makes sure it's derived from the code.

### Say what an app route requires

Every foundation operation declares its `Security:`, and an app's operations
should too - otherwise half the spec is accurate about auth and half isn't, and
a generated client can't tell which calls need a login. `apisec` returns the same
requirements the foundation uses:

```go
func RegisterRoutes(api huma.API, authSvc *auth.Service /* ... */) {
	authSvc.Register(api)
	// ... other foundation registrations ...

	huma.Register(api, huma.Operation{
		OperationID: "list-widgets",
		Method:      http.MethodGet,
		Path:        "/api/widgets",
		Errors:      []int{http.StatusUnauthorized},
		Security:    apisec.User(api),
	}, listWidgets)
}
```

`apisec.User` matches what `auth.Middleware` plus `auth.RequireUser` accept: the
session cookie, or a bearer token when the app passed `authSvc.TokenHumaConfig`
to `server.New`. `apisec.Session` is cookie-only (what the token endpoints use),
and `apisec.Public` clears the requirement for an unauthenticated route.

Writing the requirement out by hand instead - `[]map[string][]string{{"session":
{}}, {"bearer": {}}}` - happens to work in an app that enabled API tokens, and
silently produces a spec referencing an undeclared `bearer` scheme in one that
didn't. Nothing fails; the contract is just wrong.

### Generate the spec without Postgres

Put every registration call, including your app's operations, in one importable
function outside `cmd`. Call it from both `cmd/server` and `cmd/openapi`;
otherwise the generator can quietly produce only half the contract.

A `cmd/openapi/main.go` can build the API with nil database pools:

```go
package main

import (
	"encoding/json"
	"log"
	"os"

	"example.com/my-app/internal/app"
	"github.com/robert-crandall/go-home-server/auth"
	"github.com/robert-crandall/go-home-server/files"
	"github.com/robert-crandall/go-home-server/notify"
	"github.com/robert-crandall/go-home-server/server"
)

func main() {
	dir, err := os.MkdirTemp("", "my-app-openapi-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	authSvc := auth.NewService(nil, true)
	notifySvc, err := notify.NewService(nil, notify.VAPID{})
	if err != nil {
		log.Fatal(err)
	}
	filesSvc, err := files.NewService(nil, files.Options{Dir: dir})
	if err != nil {
		log.Fatal(err)
	}

	srv := server.New(server.Options{
		Title:      "My App",
		Version:    "1.0.0",
		HumaConfig: authSvc.TokenHumaConfig,
	})
	app.RegisterRoutes(srv.API, authSvc, notifySvc, filesSvc)

	if err := json.NewEncoder(os.Stdout).Encode(srv.API.OpenAPI()); err != nil {
		log.Fatal(err)
	}
}
```

Use the same title and version as `cmd/server`, then commit the result your
frontend consumes:

```bash
go run ./cmd/openapi > openapi.json
```

`RegisterRoutes` must mount the foundation and app routes. `files.NewService`
stats and write-probes `Dir`, so it still needs a real writable directory.
`TokenHumaConfig` mutates the auth service and `RegisterTokens` dereferences it,
so construct the service even though its pool is nil.

The load-bearing rule is that registration may *capture* a dependency but must
never *call* one. A database query during registration breaks offline spec
generation.

## MCP servers

Every app can expose its data to Claude (or any MCP client) through a small MCP
server, built on the shared `mcp` harness.

The design in one line: **an MCP tool is a thin client of the app's own HTTP
API.** Tools authenticate with a personal access token (`POST /api/tokens`) via
the `apiclient` package and call the same endpoints the SPA does, so they inherit
the app's auth, validation, and business logic. Domain logic never moves into the
MCP layer - if a tool needs new behavior, add or change the API first.

Register a tool as a plain typed function; the harness infers the input schema
from struct tags and validates arguments:

```go
type createNoteIn struct {
    Body string `json:"body" jsonschema:"the note text"`
}
type createNoteOut struct{ Note note `json:"note"` }

mcp.AddTool(s, "create_note", "Add a note.",
    func(ctx context.Context, in createNoteIn) (createNoteOut, error) {
        // call the app API via apiclient, return a struct
    })
```

Tool outputs must be object-shaped (a struct), so wrap slices in a struct rather
than returning a bare slice.

The binary is dual-mode. These run in **your app's** repo, where you defined
`cmd/mcp` - the foundation ships the `mcp` package, not an MCP server binary:

```bash
go run ./cmd/mcp list                 # list tools (no token needed)
go run ./cmd/mcp call <tool> '{...}'  # call a tool (needs a token)
go run ./cmd/mcp                      # serve MCP over stdio
```

`list`, `help`, and `serve` need no token; only an actual tool `call` does.

### Install it

The MCP server is a CLI you keep around, so build it somewhere on your PATH and
rebuild whenever you change a tool. `mcp.AppName` assumes the convention
`$HOME/.local/bin/<app>-mcp`:

```bash
# from your app repo
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/my-app-mcp" ./cmd/mcp
```

The name comes from the Go module path (`github.com/you/my-app` -> `my-app-mcp`),
which is also the name it reports in the MCP handshake. `go-home-template` has
this as `make install-mcp`.

### Configure it

An installed binary is launched by a desktop client from an arbitrary working
directory, so it doesn't get to rely on the app's `.env`. It reads
`~/.config/<app>.json` instead:

```json
{
  "appUrl": "https://my-app.example.com",
  "token": "pat_1_..."
}
```

`appUrl` is the app's origin (default `http://localhost:8080`), not the `/api`
path. `token` is a personal access token from `POST /api/tokens`. The file holds
a live credential, so it must be mode 0600. If you set `XDG_CONFIG_HOME` it goes
under that directory instead.

`cmd/token` writes that file for you, so nothing here has to be typed by hand:

```bash
# from your app repo, pinned to the foundation version it already requires
go run github.com/robert-crandall/go-home-server/cmd/token@"$(go list -m -f '{{.Version}}' github.com/robert-crandall/go-home-server)" \
  -url https://my-app.example.com -email you@example.com -name my-app-mcp -config my-app
```

It prompts for your password with echo off, logs in, mints the token, and writes
`~/.config/my-app.json` at 0600 (creating `~/.config` if needed). Drop `-config`
and it prints the token on stdout and nothing else, so it pipes. `MCP_APP_URL`,
`APP_EMAIL`, and `APP_PASSWORD` fill in the flags non-interactively.

Two things about that invocation. The `@<version>` form is deliberate: run bare,
`go run` would need the tool's own dependencies in *your* `go.sum`, and nothing
in your app imports them. And logging in with a password is the only way to get
the first token - `POST /api/tokens` is session-only, so a token can't mint
another token. This is exactly what the SPA does; it just skips the browser.
`go-home-template` wraps the whole thing in `make mcp-token`.

Settings resolve highest-first: `MCP_APP_URL` / `MCP_APP_TOKEN` in the real
environment, then `~/.config/<app>.json`, then a local `.env`. So a desktop
client's `env` block or a one-off `MCP_APP_TOKEN=... my-app-mcp call ...` still
wins, while a stale `.env` in whatever directory you're standing in doesn't
quietly hijack an installed binary. The client is built once per process, so
restart the MCP server after editing the config.

Wire it into your MCP client config (stdio transport). With `~/.local/bin` on
your `PATH`, a bare binary name works across hosts:

```json
{
  "mcpServers": {
    "my-app": {
      "command": "my-app-mcp"
    }
  }
}
```

For GUI desktop clients like Claude Desktop whose default `PATH` doesn't include
`~/.local/bin`, use the full path (e.g. `/Users/you/.local/bin/my-app-mcp`) -
desktop clients exec the command directly, so `~` won't expand.

No `env` block needed - that's what `~/.config/my-app.json` is for.

## Calling an LLM

The `llm` package talks to OpenAI, Anthropic, xAI, OpenRouter, and LM Studio
through one interface, so an app that wants to switch providers changes a field
instead of maintaining separate HTTP clients.

The seam is the same one the MCP harness uses: **this package owns transport
only.** Auth headers, request/response shapes, provider selection, and the error
type live here. Prompts and what you do with the reply stay in the app - there's
no prompt templating and no domain logic in the foundation.

```go
client, err := llm.New(llm.ConfigFromEnv())
if err != nil {
    // no provider configured - fail at startup, not on the first call
}

resp, err := client.Complete(ctx, llm.Request{
    Messages: []llm.Message{
        {Role: llm.System, Content: "Answer in one sentence."},
        {Role: llm.User, Content: question},
    },
    MaxTokens: 512,
})
// resp.Text, resp.Provider, resp.Model
```

Switching provider is a per-request field:

```go
resp, err := client.Complete(ctx, llm.Request{
    Provider:  llm.Anthropic, // or llm.OpenAI, llm.XAI, llm.OpenRouter, llm.LMStudio
    Model:     "some-model",  // optional; falls back to the configured one
    Messages:  msgs,
    MaxTokens: 1024,
})
```

`Temperature` is optional and set the same way. It's a `*float64` because 0 is a
real temperature - the near-greedy setting you want when parsing structured
output - so it has to be distinguishable from "unset". `llm.Temp` exists because
Go can't take the address of a literal:

```go
resp, err := client.Complete(ctx, llm.Request{
    Messages:    msgs,
    MaxTokens:   1024,
    Temperature: llm.Temp(0), // leave nil for the provider's default
})
```

Configuration uses `llm.Config` or the environment, separate from `config.Config`
so apps that never call an LLM carry nothing:

```bash
LLM_PROVIDER=anthropic        # default provider; optional (see below)
OPENAI_API_KEY=...            # OPENAI_MODEL=...
ANTHROPIC_API_KEY=...         # ANTHROPIC_MODEL=...
XAI_API_KEY=...               # XAI_MODEL=...
OPENROUTER_API_KEY=...        # OPENROUTER_MODEL=...
```

A hosted provider with no key simply isn't available. LM Studio is enabled by
its server address instead (see below). `LLM_PROVIDER` is optional when
exactly one provider is configured - the single-provider case needs no default.
With multiple providers and no `LLM_PROVIDER`, a request that doesn't name a
provider is an error, because the config genuinely became ambiguous.

### OpenRouter

Route calls through [OpenRouter](https://openrouter.ai) with a hosted key and
provider-prefixed model slug:

```bash
LLM_PROVIDER=openrouter
OPENROUTER_API_KEY=sk-or-v1-...
OPENROUTER_MODEL=anthropic/claude-sonnet-4.5
```

Requests go to `https://openrouter.ai/api/v1/chat/completions` with
`max_tokens` (the parameter most OpenRouter upstream endpoints advertise).
When `Request.Schema` is set, the client also sends
`provider: {"require_parameters": true}` so OpenRouter only routes to endpoints
that declare support for `response_format` (returning a `404` `*llm.Error` if no
endpoint supports the requested parameters) - leave `Temperature` nil when
targeting reasoning models or endpoints that do not support `temperature`.
Because OpenRouter can emit an error payload after HTTP 200 headers are already
sent on both `Complete` and `Stream`, those post-200 failures surface as plain
errors rather than `*llm.Error`.

### LM Studio

Use a local server or another machine on the LAN:

```bash
LLM_PROVIDER=lmstudio
LMSTUDIO_BASE_URL=http://192.168.1.50:1234
LMSTUDIO_MODEL=your-downloaded-model-identifier
LMSTUDIO_TTL_SECONDS=300
# LMSTUDIO_API_KEY=...        # only if server authentication is enabled
```

`LMSTUDIO_BASE_URL` is the server root, with no path, query, or fragment.
The client appends `/v1/chat/completions`; a trailing slash is fine.
There is no default address or model. The equivalent Go configuration is:

```go
client, err := llm.New(llm.Config{
    Default: llm.LMStudio,
    LMStudio: llm.LMStudioConfig{
        BaseURL:    "http://192.168.1.50:1234",
        Model:      "your-downloaded-model-identifier",
        TTLSeconds: 300,
        // APIKey is optional.
    },
})
```

An empty API key sends no `Authorization` header; a configured key sends a
bearer token. `Request.Model` can override the configured model.
`TTLSeconds` / `LMSTUDIO_TTL_SECONDS` must be a non-negative integer in seconds.
Zero or unset omits `ttl`, leaving LM Studio's server default unchanged; it
does not disable the server's timer. Invalid configuration fails in `New`,
including invalid environment values read by `ConfigFromEnv`.

**Enable JIT loading on the LM Studio server.** The `ttl` field applies when a
request JIT-loads the model, not to a model already loaded manually. LM Studio
resets the idle timer on requests and unloads an idle model when the timer
expires. See [Idle TTL and Auto-Evict](https://lmstudio.ai/docs/developer/core/ttl-and-auto-evict).

Both `Complete` and `Stream` send `ttl` only to LM Studio. Hosted requests
keep their existing endpoints and fields. LM Studio uses its documented
`max_tokens` field; OpenAI and xAI retain `max_completion_tokens`.
For structured replies, use `Complete` with `Request.Schema` as below.
LM Studio receives `response_format.type: "json_schema"` with strict mode;
choose a model that supports
[structured output](https://lmstudio.ai/docs/developer/openai-compat/structured-output).
Unsupported-model errors surface without retrying as unconstrained text.

### Request rules

A few things that surprise people, all deliberate:

- **`MaxTokens` is required.** Anthropic's API demands it and the others don't.
  Defaulting it per-provider would silently truncate the same request on one
  provider but not another, which is exactly the trap for an app that switches.
- **There's no default model.** Model names churn every few months, so a default
  baked in here would rot into calling a deprecated model. Set `Request.Model`
  or `<PROVIDER>_MODEL`.
- **`Temperature` caps at 1, not 2.** OpenAI and xAI go to 2, Anthropic stops at
  1, so 1 is the ceiling a single request can portably mean. Leaving it nil
  sends no `temperature` field at all, which also keeps OpenAI's reasoning
  models working - they reject any non-default temperature outright.
- **Messages must alternate.** An optional system message first, then strictly
  alternating user/assistant turns, starting and ending with `user`. Anything
  else means different things to different providers: Anthropic hoists the
  system message to a top-level field (so one mid-conversation is meaningless),
  silently merges consecutive same-role turns into one where OpenAI keeps them
  distinct, and continues from a trailing `assistant` message as a prefill where
  OpenAI just answers it as history. Join your fragments before calling.
- **No message may be empty.** Anthropic rejects an empty text block outright
  while OpenAI accepts it, so an app that built a message from an empty variable
  would get a provider error on one backend and a wasted call on the other.
- **A refused or filtered completion is an error, not empty text.** Anthropic
  reports it as `stop_reason: "refusal"`, OpenAI and xAI as a `refusal` field or
  `finish_reason: "content_filter"`. All of them come back as an error so an app
  can't mistake a refusal for a successful empty answer. Hitting `MaxTokens` is
  not an error - that limit is yours, and the partial text is usable. (With a
  `Schema` set it *is* an error; see [Structured
  output](#structured-output).)

All of that is checked before any HTTP happens, so a malformed request fails the
same way no matter which provider would have answered it.

### Structured output

Set `Request.Schema` and the reply is constrained to a JSON object matching a
JSON Schema. `resp.Text` holds that object as a string:

```go
resp, err := client.Complete(ctx, llm.Request{
    Messages:  msgs,
    MaxTokens: 1024,
    Schema: &llm.Schema{
        Name:        "journal_synopsis",
        Description: "a synopsis of one entry",
        JSON:        json.RawMessage(`{
            "type": "object",
            "additionalProperties": false,
            "required": ["summary", "mood"],
            "properties": {
                "summary": {"type": "string", "description": "one sentence"},
                "mood":    {"type": "string", "enum": ["good", "bad"]}
            }
        }`),
    },
})

var out synopsis
err = json.Unmarshal([]byte(resp.Text), &out)
```

It stays in `resp.Text` rather than getting a field of its own so a fake
completer that returns canned JSON, or a decorator that logs the reply, keeps
working unchanged.

This is worth using because asking for JSON in the prompt and parsing what comes
back fails often enough to matter. Replaying one real prompt against
`claude-sonnet-5`, ~8% of unconstrained responses were malformed - the model
stopped mid-string with an ordinary `stop_reason`. The constrained path failed
0 times in 174.

Anthropic uses a strict forced tool call for that measured Sonnet 5 behavior.
Only `claude-sonnet-5-5` uses native `output_config.format` JSON output instead:
[Sonnet 5.5 rejects forced tool use](https://platform.claude.com/docs/en/models/sonnet-5-5/whats-new-sonnet-5-5#forced-tool-use-is-not-supported).
That path sends no tools, leaves thinking settings alone, and reads JSON from
text blocks while ignoring thinking blocks. `Schema.Description` is prepended
to any root schema description in a copy; the caller's schema is unchanged.
Other model IDs retain the forced-tool behavior; undocumented aliases and
snapshot names are not guessed.

**The schema has to use a narrow subset**, enforced locally before any HTTP, for
the same reason `MaxTokens` is required: the providers each support a different
slice of JSON Schema, so anything wider could mean different things.

- The root must be an object.
- Types: `object`, `array`, `string`, `integer`, `number`, `boolean`.
- Every node may carry `description`. Nothing else beyond the keywords below.
- `object` needs `properties`, `required` listing every property exactly once,
  and `additionalProperties: false`.
- `array` needs `items`.
- `string` and `integer` may carry a non-empty `enum`.

Notably absent: length and numeric bounds (`minLength`, `maxItems`,
`minimum`...). OpenAI enforces them, xAI enforces them up to documented limits,
and Anthropic's tool `input_schema` accepts them and just doesn't constrain
decoding with them - so the same request would behave three ways. Nullable
fields and union types are documented on all three but left out until something
needs them.

**The rule for what belongs in that list: does getting it wrong fail silently?**
Semantic divergence does - a bounds keyword enforced by two providers and
ignored by the third produces a plausible wrong answer with no error, which is
the only thing worth spending a local check on. Provider *quotas* don't:
OpenAI's schema-size limits (10 nesting levels, 5,000 properties, and so on)
produce a 400 that names the real limit and comes back with the model attached.
Pre-empting that locally would trade a loud, accurate failure for a guess -
and since this validator is unexported and runs inside `Complete`, a caller
holding a schema the provider would accept would have no way past it short of a
module release. The stricter party can only be wrong in the direction that
blocks working code. For scale: the app this was built for runs 5 nesting levels
against the limit of 10, and 4 properties against 5,000.

Three more things:

- **An `enum` that disagrees with your parser fails silently, in both
  directions.** The schema constrains the provider, not you. A conforming model
  picks a value off your list, so a variant your parser doesn't recognise still
  arrives as valid JSON of the declared type and passes every check here - and
  then a tolerant `UnmarshalJSON` discards it with nothing logged. The reverse
  is just as quiet: a value your parser accepts but the enum doesn't offer
  becomes impossible for the model to produce, so that case simply never happens
  again. The fix for both is to stop them being two lists - derive the enum from
  the parser's own set. If you can't, assert the two are *equal*: a test that
  only checks every enum value survives the parser passes happily while the
  other direction is broken.
- **`Stream` rejects a `Schema` on every model, including Sonnet 5.5.** Older
  Anthropic models deliver a constrained answer as tool input, which arrives as
  `input_json_delta` rather than `text_delta`, so a stream would call your
  callback zero times. Use `Complete`.
- **A response the provider didn't finish is an error, not partial text.** This
  is the one place `MaxTokens` truncation *is* an error: a half-written instance
  of a schema is invalid JSON by construction, so handing it back as success is
  the exact silent corruption the schema was meant to remove. Anthropic
  requires `stop_reason: "end_turn"` for Sonnet 5.5 native JSON and `"tool_use"`
  for forced tools. OpenAI/xAI/OpenRouter/LM Studio require
  `finish_reason: "stop"`. Every other reason, including one a provider adds
  later, is an error. A successful structured response must also be one valid
  JSON object. There's no retry and no JSON repair.

There's no fallback either. If the model can't do this, the provider's 400 or
422 comes back with the model named and the provider's own reason attached (on
OpenRouter, `provider.require_parameters` produces a `404` `*llm.Error` carrying
OpenRouter's error body when no endpoint supports the requested parameters) -
not a quiet free-form completion an app would parse as JSON and fail on.

### Streaming

`Stream` runs the same request and calls you back with each chunk of assistant
text as it arrives, then returns the same assembled `Response` that `Complete`
would have:

```go
rc := http.NewResponseController(w)

resp, err := client.Stream(ctx, req, func(delta string) error {
    b, err := json.Marshal(delta) // deltas contain newlines
    if err != nil {
        return err
    }
    if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
        return err // the browser went away - stop generating
    }
    return rc.Flush()
})
// resp.Text is the whole thing, so you can persist it without re-accumulating
```

Return the write and flush errors rather than dropping them. That's what makes
abandoning a generation work: once the browser disconnects, the next write fails
and `Stream` stops instead of paying for tokens nobody will read.
`http.NewResponseController` is used instead of a `w.(http.Flusher)` assertion
because that assertion panics on a `ResponseWriter` some middleware has wrapped.

The callback runs synchronously on your goroutine - no goroutines, channels, or
buffers, so backpressure is free and there's nothing to leak. Returning an error
from it stops the stream and that error comes back from `Stream`.

Two things worth knowing:

- **Chunks are provisional until `Stream` returns `nil`.** This is the one real
  difference from `Complete`. `Complete` inspects a whole response before
  returning any of it, so it can withhold a refusal or a filtered completion;
  `Stream` can't, because those chunks are already gone. Every failure -
  refusal, a mid-stream error, a dropped connection - returns a zero `Response`
  and the caller must discard what it already emitted. Relaying to a browser,
  that means sending an explicit error event so the frontend can drop the
  partial message rather than leaving it on screen.
- **`http.Client.Timeout` bounds the entire stream, not just the headers.** The
  default is two minutes. For long generations, inject a client with a longer or
  zero `Timeout` via `llm.WithHTTPClient` and bound the call with the context
  instead.

A stream that ends without its provider's terminator is an error too, so a proxy
reset mid-answer can't quietly look like a complete one.

Not included: embeddings, retries, and token/cost accounting. None has a caller
yet and each is additive later. A non-2xx response - a rate limit or an
overload, say - comes back as an `*llm.Error` with `Status` set, which is the
seam if an app ever wants to retry:

```go
var apiErr *llm.Error
if errors.As(err, &apiErr) && apiErr.Status == 429 {
    // back off and retry, if this app cares
}
```

That's a non-2xx response. A failure a provider reports after its 200 headers
are already out (mid-stream on any provider, or on OpenRouter `Complete` calls)
comes back as a plain error - there's no wire status left to attach.

Note the package targets OpenAI's Chat Completions endpoint rather than the
newer Responses API. Chat Completions is what xAI, OpenRouter, and LM Studio
implement, so it's the common denominator that lets these providers share one
transport.
It's labeled legacy but supported, with no announced shutdown - and if that
changes, it's one fix here that every app picks up with `go get -u`.

## Start a new app

Copy `examples/minimal/main.go` into a fresh module and grow it:

```bash
mkdir -p ../my-app && cd ../my-app
go mod init github.com/you/my-app
go get github.com/robert-crandall/go-home-server@latest
# then copy examples/minimal/main.go from this repo
```

It registers the file routes, so `UPLOAD_DIR` is mandatory and the directory
must already exist - `files.NewService` refuses to create it (see the comment on
`files.NewService` for why). A minimal `.env` to get it booting:

```bash
mkdir -p uploads
cat > .env <<'ENV'
DATABASE_URL=postgres://app:app@localhost:5432/app?sslmode=disable
UPLOAD_DIR=./uploads
ENV
```

Then add your own migration `fs.FS` as a second `db.MigrationSource` (the
example shows where), register your own huma routes next to the foundation's,
and embed your own built SPA into `server.Options.SPA`. Embed a `build`
directory with `//go:embed all:build`, then handle the error from
`fs.Sub(embedded, "build")` and use the returned `fs.FS` for
`server.Options.SPA`. Without `all:`, Go still embeds `index.html` but silently
skips underscore-prefixed output such as SvelteKit's `_app/`; forgetting
`fs.Sub` is louder because `server.New` panics when `index.html` is not at the
FS root. If you don't want file uploads at all, drop the `files` service and
its `Register` call instead of setting `UPLOAD_DIR`.

The app-side layer - Svelte SPA, service worker, PWA icons, Dockerfile, compose,
CI/CD - is yours to write. This module serves whatever `fs.FS` you hand
`server.Options.SPA` and has no opinion about how you build it.

## Validation

```bash
make foundation-check   # go build/vet/test on the module
```

Integration tests are gated on `TEST_DATABASE_URL`; `make dev-db` starts a
Postgres and prints the export line.

## Acknowledged, not fixed

The bar for this repo is single-user homelab software on a private network. A
failure mode that needs a hostile party already inside the LAN, or that I can
undo by re-registering, gets a line here instead of code. Please don't "fix"
these - if you think one has actually become a problem, say so and make the case.

- **The first-user registration window.** With `ALLOW_OPEN_REGISTRATION` unset,
  `POST /api/auth/register` is open from the moment the app is reachable until
  the first account exists. The gate is also recomputed per request rather than
  latched, so soft-deleting the last user or booting against an empty database
  reopens it, silently. Both are fine here: the URLs are internal, and if the
  window ever does reopen I'll just register again. Re-registering creates a new
  user ID, so rows owned by the old user remain invisible to the new account; if
  the old user is hard-deleted, foreign keys configured with `ON DELETE CASCADE`
  will delete their rows. Not worth a `cmd/createuser` bootstrap command, a
  latched gate, or a one-time signup token to guard that window.
  `RegisterInvitation` serves a different purpose: admitting additional
  household members after bootstrap. It leaves this first-user window unchanged.

- **CSRF protection is `SameSite=Lax`.** The foundation adds no CSRF token or
  origin check. Explicit `SameSite=Lax` withholds the session cookie on
  cross-site unsafe-method requests, including form POSTs, which is enough for
  these same-origin SPAs on a private network. I accept two edges: a cross-site
  top-level navigation to a cookie-authenticated foundation `/api` GET sends
  the cookie and slides the session expiry, but the attacker cannot read the
  response and the session slide is the foundation's only state change on
  those GETs; and a same-scheme sibling origin under the same registrable
  domain is same-site, so it can send authenticated requests to this app
  origin. Please don't add a CSRF token library or origin check; if you need
  sibling apps under one apex domain isolated, say so and make the case.

- **Google sign-in identifies people by email, not by `sub`.** Google's stable
  account identifier is `sub`; email is what can change. Matching on the verified
  email instead is what makes one account work with both doors and no linking
  table, and it costs nothing when the address is a Gmail one or on a domain I
  own - Gmail addresses are never reissued. The reachable edge is a Google
  account whose address is on a domain *someone else* controls: reassign that
  mailbox and the new holder can sign in as the old one. Point this at Gmail or
  a domain you own. Please don't add a `google_sub` column and the "the sub
  changed, now what" branch that comes with it.
