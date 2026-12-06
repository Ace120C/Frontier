# Frontier

A minimal, private AI chat UI for locally installed [Ollama](https://ollama.com) models.

Go standard library + HTMX, with all assets embedded into the binary. No frontend build step, no database, no accounts — one process, one in-memory conversation, nothing written to disk.

## Why Frontier?

Most chat interfaces come with a heavy stack: JavaScript build tooling, container runtimes, and an extensive dependency tree. Frontier is intentionally the opposite — a single Go binary with embedded assets, one direct Go dependency, and no frontend build step. It is designed for people who prefer minimal tooling, a small auditable codebase, and a private, local-first workflow.

## Features

- Lists the models actually installed in Ollama; nothing is hardcoded
- Streams replies token by token over Server-Sent Events
- Shows reasoning in a collapsible "Thinking" panel for models that support it
- Renders the final reply as GitHub-flavored Markdown
- Stop button while generating (the send button turns into it)
- New chat button; a page refresh also starts a fresh conversation
- Mobile layout with an off-canvas sidebar
- Optional Tailscale mode for access from your own devices only

## Requirements

- Go 1.22 or newer
- Ollama running locally (default `http://localhost:11434`)
- At least one model installed: `ollama pull <model>`

# Supported OS
- Linux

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
# open http://127.0.0.1:8080
```

## Configuration

Environment variables:

| Variable      | Default                   | Purpose                  |
| ------------- | ------------------------- | ------------------------ |
| `ADDR`        | `127.0.0.1:8080`          | Address to listen on     |
| `OLLAMA_HOST` | `http://localhost:11434`  | Ollama API base URL      |

Command-line flags:

| Flag         | Purpose                                                      |
| ------------ | ------------------------------------------------------------ |
| `-tailscale` | Bind to the Tailscale interface address instead of localhost |

Examples:

```sh
ADDR=0.0.0.0:8080 ./frontier
OLLAMA_HOST=http://192.168.1.10:11434 ./frontier
```

`ADDR=0.0.0.0` exposes the app beyond localhost. There is no authentication, so prefer localhost or Tailscale mode.

## Usage

- Pick a model from the sidebar.
- Type a message and press the send button.
- While a reply streams, the send button becomes a stop button. Stopping removes the exchange and discards the partial answer; the abandoned question is not included in later requests.
- "New chat" clears the conversation.
- Refreshing the page also starts a fresh conversation.

## Privacy

All conversation state lives in memory. There is no database, no session store, no cookies, and no message logging. The chat page is served with `Cache-Control: no-store`, and restarting the process forgets everything.

There is a single shared conversation: every open tab and every connected device sees the same chat, and refreshing one tab resets it for all of them. This is intentional for single-user use.

## Tailscale

Expose the app on your tailnet only (no LAN exposure):

```sh
./frontier -tailscale
# open http://<tailscale-ip>:8080 from any tailnet device
```

For HTTPS with a stable MagicDNS name, keep the app on localhost and use Tailscale Serve:

```sh
# one-time: enable MagicDNS + HTTPS in the Tailscale admin console
tailscale serve --bg 8080
# open https://<node>.<tailnet>.ts.net
tailscale serve status
tailscale serve reset
```

Do not use `tailscale funnel` — this app has no authentication.

## Project layout

```text
main.go          Server, handlers, SSE streaming, Markdown rendering
index.html       Page shell and HTMX markup
css/styles.css   Layout, mobile rules, Markdown and thinking styles
js/htmx.min.js   Vendored HTMX 2.0.4
js/sse.js        Vendored HTMX Server-Sent Events extension
```
