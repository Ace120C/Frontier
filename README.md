# Frontier

A minimal, private AI chat UI for locally installed [Ollama](https://ollama.com) models and [llama.cpp](https://github.com/ggml-org/llama.cpp) servers.

Go standard library + HTMX, with all assets embedded into the binary. No frontend build step, no database, no accounts — one process, one in-memory conversation, and a single small settings file.

## Why Frontier?

Most chat interfaces come with a heavy stack: JavaScript build tooling, container runtimes, and an extensive dependency tree. Frontier is intentionally the opposite — a single Go binary with embedded assets, one direct Go dependency, and no frontend build step. It is designed for people who prefer minimal tooling, a small auditable codebase, and a private, local-first workflow.

## Features

- Lists the models installed in Ollama and the models exposed by llama.cpp, grouped by backend; nothing is hardcoded
- Streams replies token by token over Server-Sent Events
- Shows reasoning in a collapsible "Thinking" panel for models that support it
- Reasoning-effort menu in the chat bar; the levels offered are the ones the model's chat template accepts
- Renders the final reply as GitHub-flavored Markdown
- Optional web research through a [4get](https://4get.ca) instance: Frontier searches, reads the most relevant pages itself, and answers decisively with citations
- Stop button while generating (the send button turns into it)
- New chat button; a page refresh also starts a fresh conversation
- Mobile layout with an off-canvas sidebar
- Optional Tailscale mode for access from your own devices only

## Requirements

- Go 1.22 or newer
- Ollama running locally (default `http://localhost:11434`) and/or a llama.cpp server (`llama-server`) with its OpenAI-compatible API (default `http://127.0.0.1:8080`)
- At least one model installed in either backend
- Optional: a [4get](https://4get.ca) instance for web search

## Build

```sh
git clone <repository-url>
cd Frontier
go build -o frontier .
```

Or run directly without producing a binary:

```sh
go run .
```

There is no frontend build step. `index.html`, `css/`, and `js/` are embedded into the binary at compile time.

## Run

```sh
./frontier
# open http://127.0.0.1:8081
```

Frontier listens on 8081 by default so it does not collide with llama.cpp's default port, 8080. Use `ADDR` to change it.

## Backends

Frontier queries both backends when the page loads and merges their models into one picker, grouped by backend. Either or both can be running.

- **Ollama** — models come from `/api/tags` on `OLLAMA_HOST`. Thinking is requested only for models that report the `thinking` capability.
- **llama.cpp** — models come from `/v1/models` on `LLAMA_HOST`, and chat uses the OpenAI-compatible `/v1/chat/completions` endpoint. Models appear under the alias passed to `llama-server` (or their model id), and reasoning tokens are shown in the Thinking panel when the model emits them.

```sh
llama-server -m model.gguf --alias qwen4 --port 8080
```

## Web search

The globe button in the chat bar toggles web research for new messages. When it is on, Frontier researches the question before answering:

1. It queries a [4get](https://4get.ca) instance (`/api/v1/web`) and takes its instant answer when there is one.
2. It re-ranks the results by how well they match the question and picks the three most relevant pages (at most two per site).
3. It fetches those pages in parallel, extracts their text, and keeps the passages most relevant to the question.
4. The model receives the passages as grounding context and must give one decisive answer, citing the sources as numbered Markdown links. Pages it could not fetch fall back to the search engine's snippet; if every fetch fails, the answer degrades gracefully to snippet-only grounding.

Live progress ("Reading en.wikipedia.org…") is shown above the reply while the research runs. The final reply lists the sources under a collapsible "Web results" panel, with a **read** badge on pages Frontier actually read. When the button is off, replies are generated normally.

Completed research is cached in memory for 15 minutes (at most 20 questions), so asking the same question again answers instantly without touching the search instance or refetching pages. The cache lives only in memory, like the conversation itself.

Frontier does not include a search provider. You must supply your own [4get](https://4get.ca) instance and point Frontier at it in **Settings** in the sidebar, or with `FOURGET_HOST`. The value may be a full URL (`http://localhost:9090`) or a bare `host:port`.

Pressing **Save** writes the value to a JSON settings file (`{"fourget": "..."}`) and applies it immediately. The file is loaded on the next start and takes precedence over `FOURGET_HOST`, which is only the initial default when no settings file exists. Saving an empty field clears the setting and disables web search.

Frontier calls the instance's `/api/v1/web?s=<query>` endpoint, then fetches the chosen pages directly from their own servers. Page requests use a browser-like user agent, allow only `http(s)`, refuse loopback, private, and link-local addresses, and cap each response at 1 MB. If no server is configured, or the server is unreachable or returns no results, the message is answered without search context and the failure is shown in the reply.

## Configuration

Environment variables:

| Variable          | Default                       | Purpose                     |
| ----------------- | ----------------------------- | --------------------------- |
| `ADDR`            | `127.0.0.1:8081`              | Address to listen on        |
| `OLLAMA_HOST`     | `http://localhost:11434`      | Ollama API base URL         |
| `LLAMA_HOST`      | `http://127.0.0.1:8080`       | llama.cpp server base URL   |
| `FOURGET_HOST`    | not set                       | Initial 4get server URL     |
| `FRONTIER_CONFIG` | user config dir               | Settings file path          |

The default settings path is `$XDG_CONFIG_HOME/frontier/config.json` on Linux (`~/.config/frontier/config.json` when `XDG_CONFIG_HOME` is unset).

Command-line flags:

| Flag         | Purpose                                                      |
| ------------ | ------------------------------------------------------------ |
| `-tailscale` | Bind to the Tailscale interface address instead of localhost |

Examples:

```sh
ADDR=0.0.0.0:8081 ./frontier
OLLAMA_HOST=http://192.168.1.10:11434 ./frontier
LLAMA_HOST=http://192.168.1.10:8080 ./frontier
FOURGET_HOST=http://192.168.1.10:9090 ./frontier
FRONTIER_CONFIG=./config.json ./frontier
```

`ADDR=0.0.0.0` exposes the app beyond localhost. There is no authentication, so prefer localhost or Tailscale mode.

## Usage

- Pick a model from the sidebar (models are grouped by backend).
- Type a message and press the send button.
- Toggle the globe button to search the web with the configured 4get server before replying.
- Use the effort menu to set how hard the model reasons (e.g. Off, Low, High, XHigh for Qwen4). llama.cpp models send `reasoning_effort` to the server; Ollama models only offer Off, which turns thinking off.
- While a reply streams, the send button becomes a stop button. Stopping removes the exchange and discards the partial answer; the abandoned question is not included in later requests.
- "New chat" clears the conversation.
- Refreshing the page also starts a fresh conversation.

## Privacy

All conversation state lives in memory. There is no database, no session store, no cookies, and no message logging. The chat page is served with `Cache-Control: no-store`, and restarting the process forgets the conversation.

The only thing persisted to disk is the 4get server URL. It is written to the settings file only when you press **Save**, with user-only permissions (`0600`); the conversation itself is never written. When web research is enabled, the message text is sent as a query to that 4get instance and the top result pages are fetched directly from their own servers; research results are cached in memory only. The model still runs on your machine.

There is a single shared conversation: every open tab and every connected device sees the same chat, and refreshing one tab resets it for all of them. This is intentional for single-user use.

## Network safety

Frontier has no accounts, so it relies on the browser's same-origin rules plus a few server-side checks:

- API calls from another site or another local port are refused. The server checks the `Host` header against the bind address, `localhost`, the machine hostname, and Tailscale MagicDNS names (`*.ts.net`, for `tailscale serve`), and rejects cross-origin `Origin` / `Sec-Fetch-Site` requests. This blocks CSRF and DNS-rebinding pages. A wildcard bind (`ADDR=0.0.0.0:8081`) skips the `Host` check.
- Responses set `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, a `frame-ancestors 'none'` CSP, and `Referrer-Policy: no-referrer`.
- Replies are rendered as GFM without raw HTML, and the HTML is rejected for scripts, event handlers, and dangerous URL schemes before it reaches the page.
- Page fetches for web research only connect to public addresses (checked at dial time) and are capped in time and size.
- The configured 4get server URL is called by the server itself. It is not restricted to public addresses so a LAN or tailnet instance works — only point it at an instance you trust.

## Tailscale

Expose the app on your tailnet only (no LAN exposure):

```sh
./frontier -tailscale
# open http://<tailscale-ip>:8081 from any tailnet device
```

For HTTPS with a stable MagicDNS name, keep the app on localhost and use Tailscale Serve:

```sh
# one-time: enable MagicDNS + HTTPS in the Tailscale admin console
tailscale serve --bg 8081
# open https://<node>.<tailnet>.ts.net
tailscale serve status
tailscale serve reset
```

Do not use `tailscale funnel` — this app has no authentication.

## Project layout

```text
main.go          Server, handlers, backend streaming, web search, Markdown rendering
index.html       Page shell and HTMX markup
css/styles.css   Layout, mobile rules, Markdown and thinking styles
js/htmx.min.js   Vendored HTMX 2.0.4
js/sse.js        Vendored HTMX Server-Sent Events extension
```

Settings are stored outside the binary at `$XDG_CONFIG_HOME/frontier/config.json`, or at `$FRONTIER_CONFIG` if set. The file is created on the first save and contains only the 4get URL.
