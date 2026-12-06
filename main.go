package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

//go:embed index.html css js
var files embed.FS

const fragments = `
{{define "empty"}}
<div class="empty">
	<h2>Frontier</h2>
	<p>The Blazingly Fast and Private AI Chatbox</p>
</div>
{{end}}

{{define "exchange"}}
<div class="exchange">
	<div class="message user">
		<div class="avatar user">You</div>
		<div class="message-content"><p>{{.}}</p></div>
	</div>
	<div class="message ai"
		hx-ext="sse" sse-connect="/api/stream"
		sse-swap="final" sse-close="done"
		hx-swap="outerHTML">
		<div class="avatar ai">AI</div>
		<div class="message-content">
			<details class="thinking" open>
				<summary>Thinking</summary>
				<div class="thinking-body" sse-swap="thinking" hx-swap="beforeend"></div>
			</details>
			<div class="answer" sse-swap="token" hx-swap="beforeend"></div>
		</div>
	</div>
</div>
{{end}}
`

// Message matches Ollama's chat message shape.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// job is the pending request handed from POST /api/chat to GET /api/stream.
type job struct {
	model    string
	messages []Message
}

var (
	ollama = env("OLLAMA_HOST", "http://localhost:11434")
	addr   = env("ADDR", "127.0.0.1:8080")
	client = &http.Client{Timeout: 10 * time.Minute}
	tmpl   = template.Must(template.New("").Parse(fragments))
	md     = goldmark.New(goldmark.WithExtensions(extension.GFM))

	mu       sync.Mutex
	history  []Message
	pending  *job
	canThink = map[string]bool{}
)

func main() {
	tailscale := flag.Bool("tailscale", false, "bind to the Tailscale interface address")
	flag.Parse()

	if _, err := tmpl.ParseFS(files, "index.html"); err != nil {
		log.Fatal(err)
	}

	tailnet := false
	if *tailscale {
		if host, ok := tailscaleHost(); ok {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				port = "8080"
			}
			addr = net.JoinHostPort(host, port)
			tailnet = true
		} else {
			log.Printf("tailscale interface not found, keeping %s", addr)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", index)
	mux.HandleFunc("GET /api/models", models)
	mux.HandleFunc("POST /api/chat", chat)
	mux.HandleFunc("GET /api/stream", stream)
	mux.HandleFunc("POST /api/stop", stop)
	mux.HandleFunc("POST /api/new", newChat)
	mux.Handle("GET /css/", http.FileServerFS(files))
	mux.Handle("GET /js/", http.FileServerFS(files))

	if tailnet {
		log.Printf("listening on http://%s (tailnet)", addr)
	} else {
		log.Printf("listening on http://%s", addr)
	}
	log.Fatal(http.ListenAndServe(addr, mux))
}

// tailscaleHost returns the node's Tailscale IPv4 if present.
func tailscaleHost() (string, bool) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", false
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP.To4()
		if ip != nil && ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 {
			return ip.String(), true
		}
	}
	return "", false
}

func index(w http.ResponseWriter, r *http.Request) {
	// A page load starts a fresh conversation: nothing is kept across refreshes.
	mu.Lock()
	history = nil
	pending = nil
	mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := tmpl.ExecuteTemplate(w, "index.html", nil); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// models proxies Ollama's installed model list as <option> fragments.
func models(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	resp, err := client.Get(ollama + "/api/tags")
	if err != nil {
		fmt.Fprint(w, `<option value="">Ollama offline</option>`)
		return
	}
	defer resp.Body.Close()

	var data struct {
		Models []struct {
			Name         string   `json:"name"`
			Capabilities []string `json:"capabilities"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		fmt.Fprint(w, `<option value="">Ollama error</option>`)
		return
	}
	if len(data.Models) == 0 {
		fmt.Fprint(w, `<option value="">No models installed</option>`)
		return
	}
	mu.Lock()
	for _, m := range data.Models {
		canThink[m.Name] = slices.Contains(m.Capabilities, "thinking")
	}
	mu.Unlock()
	for _, m := range data.Models {
		name := html.EscapeString(m.Name)
		fmt.Fprintf(w, `<option value="%s">%s</option>`, name, name)
	}
}

// chat appends the user message, stashes the pending job, and returns the
// user bubble plus an empty AI bubble that opens the SSE stream.
func chat(w http.ResponseWriter, r *http.Request) {
	msg := strings.TrimSpace(r.FormValue("message"))
	if msg == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	mu.Lock()
	// A trailing user message means the previous generation was stopped before
	// replying; forget it so the abandoned question never reaches the model.
	if n := len(history); n > 0 && history[n-1].Role == "user" {
		history = history[:n-1]
	}
	history = append(history, Message{"user", msg})
	pending = &job{model: r.FormValue("model"), messages: append([]Message(nil), history...)}
	mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, "exchange", msg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// stream runs the Ollama generation and relays tokens as SSE events.
func stream(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	p := pending
	pending = nil
	think := false
	if p != nil {
		think = canThink[p.model]
	}
	mu.Unlock()
	if p == nil {
		// Non-200 tells EventSource to give up instead of reconnecting.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	body, _ := json.Marshal(map[string]any{
		"model":    p.model,
		"messages": p.messages,
		"stream":   true,
		"think":    think,
	})
	req, err := http.NewRequestWithContext(r.Context(), "POST", ollama+"/api/chat", bytes.NewReader(body))
	if err != nil {
		send(w, fl, "token", "⚠ "+err.Error())
		send(w, fl, "done", "")
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		send(w, fl, "token", "⚠ "+err.Error())
		send(w, fl, "done", "")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		send(w, fl, "token", "⚠ "+strings.TrimSpace(string(b)))
		send(w, fl, "done", "")
		return
	}

	var answer, reasoning strings.Builder
	finished := false
	dec := json.NewDecoder(resp.Body)
	for {
		var c struct {
			Message struct {
				Content  string `json:"content"`
				Thinking string `json:"thinking"`
			} `json:"message"`
			Done  bool   `json:"done"`
			Error string `json:"error"`
		}
		if err := dec.Decode(&c); err != nil {
			break
		}
		if c.Error != "" {
			send(w, fl, "token", "\n\n⚠ "+c.Error)
			break
		}
		if c.Message.Thinking != "" {
			reasoning.WriteString(c.Message.Thinking)
			send(w, fl, "thinking", c.Message.Thinking)
		}
		if c.Message.Content != "" {
			answer.WriteString(c.Message.Content)
			send(w, fl, "token", c.Message.Content)
		}
		if c.Done {
			finished = true
			break
		}
	}

	// Only a complete reply joins the conversation. A stopped generation
	// leaves the user message unanswered; the next message discards it.
	if finished && answer.Len() > 0 {
		mu.Lock()
		history = append(history, Message{"assistant", answer.String()})
		mu.Unlock()
	}
	// If the client is still listening, replace the live bubble so it stops
	// looking like a stream (this is also where Markdown gets rendered).
	if r.Context().Err() == nil {
		sendHTML(w, fl, "final", renderFinal(reasoning.String(), answer.String()))
	}
	send(w, fl, "done", "")
}

func newChat(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	history = nil
	pending = nil
	mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tmpl.ExecuteTemplate(w, "empty", nil)
}

// stop exists only to give the Stop button a request whose response deletes
// the exchange. Removing the SSE source closes the EventSource, which cancels
// the stream request and with it the Ollama generation.
func stop(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// send writes one SSE event with HTML-escaped text data.
func send(w http.ResponseWriter, fl http.Flusher, event, data string) {
	sendHTML(w, fl, event, html.EscapeString(data))
}

// sendHTML writes one SSE event with raw HTML data (used for final renders).
func sendHTML(w http.ResponseWriter, fl http.Flusher, event, data string) {
	fmt.Fprintf(w, "event: %s\n", event)
	for _, line := range strings.Split(data, "\n") {
		fmt.Fprintf(w, "data: %s\n", line)
	}
	fmt.Fprint(w, "\n")
	fl.Flush()
}

// renderFinal builds the completed AI bubble: collapsible reasoning + rendered
// Markdown. It replaces the whole .message.ai element so the SSE attributes
// that marked it as streaming disappear with it.
func renderFinal(reasoning, answer string) string {
	var b strings.Builder
	b.WriteString(`<div class="message ai"><div class="avatar ai">AI</div><div class="message-content">`)
	if reasoning != "" {
		b.WriteString(`<details class="thinking"><summary>Thinking</summary><div class="thinking-body">`)
		b.WriteString(html.EscapeString(reasoning))
		b.WriteString(`</div></details>`)
	}
	var out bytes.Buffer
	if err := md.Convert([]byte(answer), &out); err != nil {
		out.Reset()
		out.WriteString("<p>")
		out.WriteString(html.EscapeString(answer))
		out.WriteString("</p>")
	}
	b.WriteString(`<div class="md">`)
	b.Write(out.Bytes())
	b.WriteString(`</div></div></div>`)
	return b.String()
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
