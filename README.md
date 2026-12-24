# rumbo-claude

An **external** rumbo provider that uses a Claude Pro or Max subscription.
It is a program of its own that speaks rumbo's Agent Provider Protocol,
version 1, on its stdin and stdout. It does not change rumbo, is not
registered by itself, and has its own code for the protocol, so it builds
without rumbo's repository.

## Install

It needs Go 1.27.3 or later, on Linux, macOS, or Windows. It has been used
on Linux only; it builds for macOS and Windows, where it has not been run
yet.

It is a rumbo plugin, `claude`, which brings the provider `claude`. With
rumbo 0.9.0 or later, which builds a plugin where it is added:

```sh
rumbo plugin add <address of this repository>   # or the path of a copy of it
```

rumbo copies the repository, builds it with Go (`plugin.yaml` says how),
and starts the provider, which is the test that it works. `rumbo plugin
update claude` brings it up to date and builds it again; `rumbo plugin rm
claude` takes it out. Your sign-in is kept apart, and stays.

If you registered it by hand before, as `claude`, the plugin is refused
while that registration is there. Take out the line `command:` under
`providers:`, `claude:` in rumbo's `config.yaml`, and add the plugin: the
model and the options you set for it are kept, and apply to the plugin's.
`rumbo provider rm claude` works too, but takes those with it.

Without plugins, build it and register it yourself:

```sh
# From the rumbo-claude directory; on Windows it writes rumbo-claude.exe:
go build -buildvcs=false .
rumbo provider add claude "$PWD/rumbo-claude"
```

Then:

```sh
rumbo -p claude
```

In rumbo's interface:

1. `/login` gives a link: open it in your browser.
2. Sign in with your Claude account and accept the authorization.
3. Paste the `code#state` code Anthropic shows (the final URL, with `code`
   and `state`, is taken too). It is asked for as a secret.
4. `/use claude` offers the models your account can use.
5. `/account` says whether a sign-in is stored, with the link to your plan's
   usage.
6. `/providers claude usage` says how much of the subscription's limits is
   used (the five-hour session, the week, and any per-model week), and when
   each resets. It asks the endpoint Claude Code uses, which is not part of
   Anthropic's public API and may change.
7. `/logout` deletes this provider's tokens on this machine. It does **not**
   revoke them at Anthropic, or sign out other programs.

It signs in with [pi](https://pi.dev)'s **copy code** flow, so the browser
can be on another machine: there is no local listener, and no browser is
opened for you. pi's alternative, an HTTP callback, is not implemented.

## Credentials

- Tokens are kept in `$XDG_CONFIG_HOME/rumbo-claude/claude.json`, or in
  `~/.config/rumbo-claude/claude.json` when that variable is not set, and in
  `~/Library/Application Support/rumbo-claude/claude.json` on macOS, and
  in `%AppData%\rumbo-claude\claude.json` on Windows.
- The directory is private (`0700`), and so is the file (`0600`), which is
  written atomically. Windows has no such modes; there the profile's own
  permissions keep it.
- A token is renewed five minutes before it expires, and renewed and the
  request retried once when the API rejects it with HTTP 401. A file lock,
  which a cancel interrupts, coordinates the processes, so one reuses a
  renewal another already made.
- Temporary network failures, overload, and the limits of the OAuth endpoint
  are reported to rumbo as retryable. A cancel is never retried.
- When OAuth says which scopes it granted, `user:inference` is checked before
  the tokens are stored; a renewal that leaves the scopes out keeps the
  earlier ones.
- It does not read, import, or change the credentials of pi or Claude Code.
- It does not use `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ant`
  profiles, or an API URL from the environment instead of signing in.

## Models and options

After signing in, `rumbo provider models claude` lists the model IDs with
what each one takes, and `rumbo provider set claude model=<model-id>`
chooses the one new sessions start with.

`rumbo provider show claude` says what every option does and its value:

| Option | What it chooses |
|---|---|
| `effort` | How much the model thinks and how thorough it is |
| `thinking`, `thinking_budget` | Whether it thinks before it answers, and with how many tokens on the older models |
| `thinking_display` | Whether you see what it thinks: `summarized`, `titles`, `updates`, or `omitted` |
| `fallback` | Who answers when the model declines for safety |
| `task_budget` | How many tokens it plans each task for |
| `cache_ttl` | How long a conversation stays in the cache: `5m` or `1h` |
| `parallel_tools` | Whether it can call several tools at once |
| `web_search`, `web_fetch` | Whether it can search the web, and read pages. Anthropic runs both |
| `web_max_uses`, `web_fetch_tokens` | How many times it can use each in an answer, and how much of a page it reads |
| `web_domains`, `web_blocked_domains`, `web_country` | Where it looks, and for which country |
| `speed` | `fast`, on the models that have it. **Anthropic charges it to your usage credits, not to the subscription** |

Searches and pages can take more of your limits than they seem to:

- `web_fetch` reads about 25,000 tokens of a page at most. With
  `web_fetch_tokens=0` there is no limit, and one long page can take most of
  the context: `https://go.dev/dl/` took 700,000 tokens.
- What a search or a page brings stays in the conversation, and each request
  after it reads it again.

An option you do not choose is not sent, except for that limit of a page and
only with `web_fetch`. The Priority Tier and the region requests are
processed in are of organizations with an API key, so they are not offered.

With rumbo 0.6.0 or later, these set an option for the provider, show it,
and clear it:

```sh
rumbo provider set claude effort=high
rumbo provider show claude
rumbo provider set claude effort=
```

In the terminal UI, `/session-set effort=low` sets it for one session over
the provider's, and `/session-set effort=` gives the session the provider's
again. When neither sets one, the model uses its own default.

rumbo 0.6.0 does not carry over what 0.5.0 and earlier registered: after
upgrading from those, register the executable again and set its settings
again.

## What it sends and receives

It streams text, tool calls and results, signed reasoning, token usage, and
the context's size when the API reports it. What the model thinks, when
`thinking_display` asks for it, and what it searches are told apart from the
answer, which a rumbo later than 0.16.0 shows. A text that cites pages links
to them. Rate limits and overload are marked for a retry, also when they
come inside the stream after an HTTP 200.
A stream without `message_stop` and a stop reason is not taken for a whole
response, and the HTTP body is always closed. A context too large for the
model is reported to rumbo, which compacts it.

The images of a tool's result, such as an image file rumbo's `read` shows or
a screenshot of its computer tool, go to the model after the result's text,
as image blocks of the result. Those a person gives with a task, or with
what they tell a run, go before their words, as the API advises.

Tools keep their whole JSON Schema, `$defs`, unions, and
`additionalProperties` included. The context's size is asked of the API for
each model, for at most five seconds, until an answer is valid, and that one
is kept: a temporary failure does not leave the size unknown for good.

## Compatibility and warning

It reproduces the public OAuth parameters and the Claude Code compatibility
pi uses: the OAuth client, the scopes, the `claude-cli` and beta headers,
Claude Code's system prefix, and the canonical tool names on the wire. rumbo
gets its tools' own names back. **It adds that prefix to the system prompt
it is sent**: a decision of this external provider, not a change to rumbo's
transcript or to the rules of rumbo's repository.

This is not an official Anthropic integration. Anthropic's terms may not
allow a subscription to be used by a third-party program; that it can be
done does not mean it is allowed. Anthropic may refuse it, change the flow,
or restrict the account. The requests it takes count against the
subscription's limits. Nothing falls back to billing an API key.

It has been used with a real subscription account: long sessions with
`claude-opus-5-5`, with tool calls, signed reasoning, prompt caching, and
compaction, and an image in a tool's result that the model read back
correctly. The options were tried with `claude-opus-5-6`, but for `speed`,
`thinking`, `web_domains`, and a `fallback` of your own models, which were
only tried against a local server.

The API says it refuses the thinking of a session whose tools or
instructions changed. This provider then asks again without that thinking.
With a subscription it was seen to leave it out by itself, with no error.

## Keeping up with rumbo

`protocol/types.go` and `protocol/serve.go` began as copies of rumbo's, from
when it was written in Go, and are now this repository's own. rumbo's
protocol only grows, and a host ignores what it does not know. When it does
grow, `docs/protocol.md` in rumbo's repository says how: add what is new to
those two files, and send it from `internal/claude`.

## Tests

```sh
gofmt -l .
go vet ./...
go test -race ./...
go build -buildvcs=false .
```

The tests call no outside service: they run against local HTTP servers, and
the real protocol in a subprocess. They cover PKCE, the OAuth state,
cancelling, shared renewal and rotation, permissions, errors that show no
token, streaming, tools and the images of their results, reasoning, caching,
options, searches and what they cite, pauses, the subscription's usage, and
a real JSON-RPC session.

## Provenance

The Messages adapter, the credential store, and the protocol's server and
types come from rumbo (MIT, `LICENSE`), changed to work on their own. The
OAuth flow and the Claude Code compatibility follow pi's
`packages/ai/src/auth/oauth/anthropic.ts` and
`packages/ai/src/api/anthropic-messages.ts` (MIT, `LICENSE.pi`).
