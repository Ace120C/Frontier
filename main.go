package main

import (
	"bufio"
	"bytes"
	"context"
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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
			<div class="search-status" sse-swap="status" hx-swap="innerHTML"></div>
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
	backend  string
	model    string
	messages []Message
	search   bool
	effort   string
}

var (
	ollama = env("OLLAMA_HOST", "http://localhost:11434")
	llama  = env("LLAMA_HOST", "http://127.0.0.1:8080")
	addr   = env("ADDR", "127.0.0.1:8081")
	client = &http.Client{Timeout: 10 * time.Minute}
	probe  = &http.Client{Timeout: 4 * time.Second}
	tmpl   = template.Must(template.New("").Parse(fragments))

	// md renders replies as GFM. It is deliberately built without
	// html.WithUnsafe(): raw HTML from the model is escaped, and goldmark
	// refuses javascript:/vbscript:/file: link targets. renderMarkdown
	// re-checks the output as a second line of defence.
	md = goldmark.New(goldmark.WithExtensions(extension.GFM))

	mu       sync.Mutex
	history  []Message
	pending  *job
	canThink = map[string]bool{}

	fourgetMu sync.RWMutex
	fourget   = env("FOURGET_HOST", "")

	configPath = defaultConfigPath()
)

// config is the on-disk settings file.
type config struct {
	Fourget string `json:"fourget"`
}

// pageData fills the server-side values in index.html.
type pageData struct {
	Fourget string
	Effort  template.HTML // effort <option>s for the default model
}

func main() {
	tailscale := flag.Bool("tailscale", false, "bind to the Tailscale interface address")
	flag.Parse()

	// Saved settings take precedence over FOURGET_HOST. Only the 4get URL is
	// persisted; the conversation never is.
	if c, ok := loadConfig(configPath); ok {
		if v, err := normalizeFourget(c.Fourget); err == nil {
			setFourget(v)
		} else {
			log.Printf("ignoring invalid fourget in %s: %v", configPath, err)
		}
	}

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
	mux.HandleFunc("GET /api/effort", efforts)
	mux.HandleFunc("POST /api/chat", chat)
	mux.HandleFunc("GET /api/stream", stream)
	mux.HandleFunc("POST /api/stop", stop)
	mux.HandleFunc("POST /api/new", newChat)
	mux.HandleFunc("GET /api/export", export)
	mux.HandleFunc("POST /api/settings", settings)
	mux.Handle("GET /css/", http.FileServerFS(files))
	mux.Handle("GET /js/", http.FileServerFS(files))

	handler := guard(mux, allowedHosts(addr))
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if tailnet {
		log.Printf("listening on http://%s (tailnet)", addr)
	} else {
		log.Printf("listening on http://%s", addr)
	}
	log.Fatal(srv.ListenAndServe())
}

// allowedHosts builds the Host allowlist that defeats DNS rebinding: the bind
// address itself, localhost for loopback binds, the machine hostname, and
// Tailscale MagicDNS names (tailscale serve keeps the MagicDNS Host header
// when proxying to localhost). A wildcard bind exposes every interface on
// purpose, so it returns nil and skips the check.
func allowedHosts(addr string) map[string]bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "" || host == "0.0.0.0" || host == "::" {
		return nil
	}
	allowed := map[string]bool{host: true}
	if host == "localhost" {
		allowed["127.0.0.1"], allowed["::1"] = true, true
	} else if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		allowed["localhost"], allowed["127.0.0.1"], allowed["::1"] = true, true, true
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		h = strings.ToLower(h)
		allowed[h] = true
		if short, _, ok := strings.Cut(h, "."); ok {
			allowed[short] = true
		}
	}
	return allowed
}

// guard is the browser-facing trust boundary. The app has no accounts, so it
// relies on the Host allowlist against DNS rebinding and on the browser's
// Origin / Sec-Fetch-Site headers against cross-origin calls (CSRF). API
// calls from another site or another local port are refused; plain page
// navigation stays allowed so external links still open the UI. Non-browser
// clients such as curl send neither header and keep working.
func guard(next http.Handler, hosts map[string]bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hosts != nil {
			h := hostOnly(r.Host)
			if !hosts[h] && !strings.HasSuffix(h, ".ts.net") {
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
		}
		// Sec-Fetch-Site is sent by browsers on every request. Anything other
		// than same-origin/none on the API (including cross-site or same-site
		// from another port) is a cross-origin call.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			switch r.Header.Get("Sec-Fetch-Site") {
			case "", "same-origin", "none":
			default:
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		// State-changing requests that carry an Origin must be same-origin.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					http.Error(w, "forbidden origin", http.StatusForbidden)
					return
				}
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// hostOnly strips the port and IPv6 brackets from a Host header value.
func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.Trim(host, "[]"))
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

	// Render the effort menu for the model the dropdown selects by default
	// (the first listed model) so it is correct without a client-side
	// request that could race the model list.
	effort := effortOptions(defaultBackend())
	data := pageData{Fourget: getFourget(), Effort: template.HTML(effort)}
	if err := tmpl.ExecuteTemplate(w, "index.html", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// defaultBackend returns the backend of the first model the dropdown will
// select, or "" when no models are installed.
func defaultBackend() string {
	for _, g := range modelGroups() {
		if len(g.names) > 0 {
			return g.backend
		}
	}
	return ""
}

// modelGroup is one backend's installed models.
type modelGroup struct {
	backend string
	label   string
	names   []string
}

// modelGroups lists the installed models from both backends. Both probes run
// in parallel so a slow or dead backend does not stall the other.
func modelGroups() []modelGroup {
	var ollamaNames, llamaNames []string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); ollamaNames = listOllama() }()
	go func() { defer wg.Done(); llamaNames = listLlama() }()
	wg.Wait()
	return []modelGroup{
		{"ollama", "Ollama", ollamaNames},
		{"llama", "llama.cpp", llamaNames},
	}
}

// models lists the installed models from Ollama and llama.cpp as <option>
// fragments, grouped by backend.
func models(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	groups := modelGroups()

	total := 0
	for _, g := range groups {
		total += len(g.names)
	}
	if total == 0 {
		fmt.Fprint(w, `<option value="">No models available</option>`)
		return
	}

	for _, g := range groups {
		if len(g.names) == 0 {
			continue
		}
		fmt.Fprintf(w, `<optgroup label="%s">`, g.label)
		for _, name := range g.names {
			value := html.EscapeString(g.backend + ":" + name)
			fmt.Fprintf(w, `<option value="%s">%s</option>`, value, html.EscapeString(name))
		}
		fmt.Fprint(w, `</optgroup>`)
	}
}

// listOllama returns Ollama's installed model names and refreshes the
// thinking-capability cache used when building chat requests.
func listOllama() []string {
	resp, err := probe.Get(ollama + "/api/tags")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var data struct {
		Models []struct {
			Name         string   `json:"name"`
			Capabilities []string `json:"capabilities"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}

	names := make([]string, 0, len(data.Models))
	caps := make(map[string]bool, len(data.Models))
	for _, m := range data.Models {
		names = append(names, m.Name)
		caps[m.Name] = slices.Contains(m.Capabilities, "thinking")
	}
	mu.Lock()
	canThink = caps
	mu.Unlock()
	return names
}

// listLlama returns the models exposed by a llama.cpp server.
func listLlama() []string {
	resp, err := probe.Get(llama + "/v1/models")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var data struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}

	names := make([]string, 0, len(data.Data))
	for _, m := range data.Data {
		if m.ID != "" {
			names = append(names, m.ID)
		}
	}
	return names
}

var (
	effortTuple = regexp.MustCompile(`reasoning_effort not in\s*\(([^)]*)\)`)
	quotedWord  = regexp.MustCompile(`'[^']*'`)

	effortMu    sync.Mutex
	llamaEffort []string // cached levels, non-nil once fetched
)

// efforts returns the <option> fragments of the reasoning-effort menu for the
// selected model. llama.cpp models advertise the effort levels their chat
// template accepts; Ollama has no effort levels and only offers the off
// switch for thinking.
func efforts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	backend, _, _ := strings.Cut(r.URL.Query().Get("model"), ":")
	fmt.Fprint(w, effortOptions(backend))
}

// effortOptions builds the <option> fragments for one backend.
func effortOptions(backend string) string {
	levels := []string{"off"}
	if backend == "llama" {
		levels = llamaEffortLevels()
	}

	var b strings.Builder
	b.WriteString(`<option value="">Default</option>`)
	for _, e := range levels {
		if e == "" {
			continue
		}
		label := strings.ToUpper(e[:1]) + e[1:]
		if e == "xhigh" {
			label = "XHigh"
		}
		fmt.Fprintf(&b, `<option value="%s">%s</option>`, html.EscapeString(e), html.EscapeString(label))
	}
	return b.String()
}

// llamaEffortLevels parses the effort levels accepted by the chat template of
// the running llama.cpp server, e.g. ('xhigh', 'high', 'low', 'off'). A failed
// probe is not cached, so a backend that was still starting up is retried on
// the next request instead of pinning an empty menu.
func llamaEffortLevels() []string {
	effortMu.Lock()
	defer effortMu.Unlock()
	if llamaEffort != nil {
		return llamaEffort
	}

	levels := make([]string, 0, 4)
	ok := false
	if resp, err := probe.Get(llama + "/props"); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var props struct {
				ChatTemplate string `json:"chat_template"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&props) == nil {
				ok = true
				if m := effortTuple.FindStringSubmatch(props.ChatTemplate); m != nil {
					for _, q := range quotedWord.FindAllString(m[1], -1) {
						levels = append(levels, strings.Trim(q, "'\""))
					}
				}
			}
		}
	}
	if !ok {
		return []string{"off"}
	}
	// Order the menu from off upwards; unknown levels sort last.
	slices.SortStableFunc(levels, func(a, b string) int { return effortRank(a) - effortRank(b) })
	llamaEffort = levels
	return llamaEffort
}

// effortRank orders effort levels for display.
func effortRank(e string) int {
	switch e {
	case "off":
		return 0
	case "low":
		return 1
	case "medium":
		return 2
	case "high":
		return 3
	case "xhigh":
		return 4
	}
	return 5
}

// chat appends the user message, stashes the pending job, and returns the
// user bubble plus an empty AI bubble that opens the SSE stream.
func chat(w http.ResponseWriter, r *http.Request) {
	msg := strings.TrimSpace(r.FormValue("message"))
	if msg == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	backend, model, ok := strings.Cut(r.FormValue("model"), ":")
	if !ok || backend == "" || model == "" {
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
	pending = &job{
		backend:  backend,
		model:    model,
		messages: append([]Message(nil), history...),
		search:   r.FormValue("search") != "",
		effort:   r.FormValue("effort"),
	}
	mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, "exchange", msg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// stream runs the selected backend's generation and relays tokens as SSE
// events.
func stream(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	p := pending
	pending = nil
	think := false
	if p != nil && p.backend == "ollama" {
		// Ollama has no effort levels; effort only maps to its thinking switch.
		think = canThink[p.model] && p.effort != "off"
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

	// When search is enabled, research the question first: search 4get, read
	// the most relevant pages, and give them to the model as a system message.
	// The results are not stored in history, so a later turn researches only
	// its own question.
	messages := p.messages
	var sources []Source
	if p.search {
		query := ""
		if n := len(p.messages); n > 0 {
			query = p.messages[n-1].Content
		}
		base := getFourget()
		switch {
		case base == "":
			send(w, fl, "status", "No 4get server configured. Set one in Settings.")
		case query == "":
		default:
			var res researchResult
			var err error
			res, err = research(r.Context(), base, query, func(msg string) { send(w, fl, "status", msg) })
			switch {
			case err != nil:
				send(w, fl, "status", "Web search failed: "+err.Error())
			case len(res.sources) == 0:
				send(w, fl, "status", "No web results found.")
			default:
				sources = res.sources
				messages = append([]Message{{Role: "system", Content: searchPrompt(query, res.instant, res.sources)}}, p.messages...)
			}
		}
	}

	// The user may have hit Stop while the search was running.
	if r.Context().Err() != nil {
		return
	}

	payload := map[string]any{
		"model":    p.model,
		"messages": messages,
		"stream":   true,
	}
	endpoint := ollama + "/api/chat"
	if p.backend == "llama" {
		endpoint = llama + "/v1/chat/completions"
		if p.effort != "" {
			payload["reasoning_effort"] = p.effort
		}
	} else if think {
		payload["think"] = true
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(r.Context(), "POST", endpoint, bytes.NewReader(body))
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
	var finished bool
	if p.backend == "llama" {
		finished = readLlama(resp.Body, &answer, &reasoning, w, fl)
	} else {
		finished = readOllama(resp.Body, &answer, &reasoning, w, fl)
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
		sendHTML(w, fl, "final", renderFinal(reasoning.String(), answer.String(), sources))
	}
	send(w, fl, "done", "")
}

// readOllama relays an Ollama NDJSON chat stream, returning true when the
// response completed cleanly.
func readOllama(body io.Reader, answer, reasoning *strings.Builder, w http.ResponseWriter, fl http.Flusher) bool {
	dec := json.NewDecoder(body)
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
			return false
		}
		if c.Error != "" {
			send(w, fl, "token", "\n\n⚠ "+c.Error)
			return false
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
			return true
		}
	}
}

// readLlama relays a llama.cpp OpenAI-compatible SSE chat stream, returning
// true when it sees the [DONE] sentinel. It reads whole lines with bufio.Reader
// instead of bufio.Scanner so a single unusually large data: line (a big token
// payload) cannot hit a fixed token limit and abort the stream.
func readLlama(body io.Reader, answer, reasoning *strings.Builder, w http.ResponseWriter, fl http.Flusher) bool {
	br := bufio.NewReader(body)
	for {
		line, err := br.ReadString('\n')
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
			data = strings.TrimSpace(data)
			if data == "[DONE]" {
				return true
			}

			var c struct {
				Choices []struct {
					Delta struct {
						Content   string `json:"content"`
						Reasoning string `json:"reasoning_content"`
					} `json:"delta"`
				} `json:"choices"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(data), &c) == nil {
				if c.Error != nil {
					send(w, fl, "token", "\n\n⚠ "+c.Error.Message)
					return false
				}
				if len(c.Choices) > 0 {
					d := c.Choices[0].Delta
					if d.Reasoning != "" {
						reasoning.WriteString(d.Reasoning)
						send(w, fl, "thinking", d.Reasoning)
					}
					if d.Content != "" {
						answer.WriteString(d.Content)
						send(w, fl, "token", d.Content)
					}
				}
			}
		}
		if err != nil {
			return false
		}
	}
}

func newChat(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	history = nil
	pending = nil
	mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tmpl.ExecuteTemplate(w, "empty", nil)
}

// export serves the current conversation as a Markdown download. The chat
// lives only in memory and a refresh clears it, so this is the one way to
// keep a conversation for later reference.
func export(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	messages := slices.Clone(history)
	mu.Unlock()

	now := time.Now()
	var b strings.Builder
	b.WriteString("# Frontier conversation\n\n")
	b.WriteString("Exported " + now.Format("2006-01-02 15:04") + "\n")
	if len(messages) == 0 {
		b.WriteString("\n_The conversation is empty._\n")
	}
	for _, m := range messages {
		who := "AI"
		if m.Role == "user" {
			who = "You"
		}
		b.WriteString("\n## " + who + "\n\n" + strings.TrimSpace(m.Content) + "\n")
	}

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="frontier-`+now.Format("2006-01-02-150405")+`.md"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(b.String()))
}

// stop exists only to give the Stop button a request whose response deletes
// the exchange. Removing the SSE source closes the EventSource, which cancels
// the stream request and with it the model generation.
func stop(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// send writes one SSE event with HTML-escaped text data.
func send(w http.ResponseWriter, fl http.Flusher, event, data string) {
	sendHTML(w, fl, event, html.EscapeString(data))
}

// sendHTML writes one SSE event with raw HTML data (used for final renders).
// CR and CRLF are normalized to LF and every line is prefixed with "data: " so
// model or page content can never inject its own SSE fields.
func sendHTML(w http.ResponseWriter, fl http.Flusher, event, data string) {
	data = strings.ReplaceAll(data, "\r\n", "\n")
	data = strings.ReplaceAll(data, "\r", "\n")
	fmt.Fprintf(w, "event: %s\n", event)
	for _, line := range strings.Split(data, "\n") {
		fmt.Fprintf(w, "data: %s\n", line)
	}
	fmt.Fprint(w, "\n")
	fl.Flush()
}

// renderFinal builds the completed AI bubble: collapsible reasoning, rendered
// Markdown, and the web sources when search was used. It replaces the whole
// .message.ai element so the SSE attributes that marked it as streaming
// disappear with it.
func renderFinal(reasoning, answer string, sources []Source) string {
	var b strings.Builder
	b.WriteString(`<div class="message ai"><div class="avatar ai">AI</div><div class="message-content">`)
	if reasoning != "" {
		b.WriteString(`<details class="thinking"><summary>Thinking</summary><div class="thinking-body">`)
		b.WriteString(html.EscapeString(reasoning))
		b.WriteString(`</div></details>`)
	}
	b.WriteString(`<div class="md">`)
	b.WriteString(renderMarkdown(answer))
	b.WriteString(`</div>`)
	b.WriteString(renderSources(sources))
	b.WriteString(`</div></div>`)
	return b.String()
}

// renderMarkdown converts a reply to HTML for <div class="md">. goldmark runs
// without html.WithUnsafe(), so raw HTML is escaped and dangerous URL schemes
// are dropped; the output scan keeps that invariant even if the renderer
// configuration changes. Any failure falls back to escaped plain text.
func renderMarkdown(src string) string {
	var out bytes.Buffer
	if err := md.Convert([]byte(src), &out); err != nil || unsafeHTML(out.String()) {
		return "<pre>" + html.EscapeString(src) + "</pre>"
	}
	return out.String()
}

// reEventHandler matches an inline event handler attribute inside a real tag.
var reEventHandler = regexp.MustCompile(`<[a-z][^>]*\son[a-z]+\s*=`)

// unsafeHTML reports whether rendered Markdown contains active content that
// must never reach the page: a script element, an inline event handler, or a
// javascript:/vbscript: link or image source, or a data: link. ("data:image"
// in an image source is left to goldmark, which only allows image types.)
func unsafeHTML(s string) bool {
	l := strings.ToLower(s)
	for _, bad := range []string{
		"<script",
		`href="javascript:`, `href='javascript:`,
		`src="javascript:`, `src='javascript:`,
		`href="vbscript:`, `href='vbscript:`,
		`src="vbscript:`, `src='vbscript:`,
		`href="data:`, `href='data:`,
	} {
		if strings.Contains(l, bad) {
			return true
		}
	}
	return reEventHandler.MatchString(l)
}

// Source is one 4get web result. Content holds the query-focused excerpt
// extracted from the page itself, and Read reports whether the page was
// actually fetched (Content then beats Snippet).
type Source struct {
	Title   string
	URL     string
	Snippet string
	Content string
	Read    bool
}

// researchResult is one completed web research: the search engine's instant
// answer (possibly empty) plus the sources, some of them read.
type researchResult struct {
	instant string
	sources []Source
}

// Research tuning. The AI reads the three most relevant pages per question;
// excerpts are budgeted so the prompt stays small and generation stays fast.
const (
	searchResults = 10 // results taken from 4get
	searchPages   = 3  // pages the AI actually reads
	fetchTimeout  = 10 * time.Second
	maxFetchBytes = 1 << 20 // HTML read cap per page
	pageTextCap   = 6000    // excerpt runes kept per page
	totalTextCap  = 12000   // excerpt runes kept across pages
	researchTTL   = 15 * time.Minute
	researchMax   = 20 // cached research entries
)

// researchCache memoizes completed research per query so a repeated question
// answers instantly. Memory-only: nothing is persisted, like the chat itself.
var (
	researchMu    sync.Mutex
	researchCache = map[string]researchEntry{}
)

type researchEntry struct {
	res researchResult
	at  time.Time
}

// searchWeb asks a 4get server for web results plus any instant answer.
func searchWeb(ctx context.Context, base, query string) (researchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	endpoint := strings.TrimRight(base, "/") + "/api/v1/web?s=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return researchResult{}, err
	}
	req.Header.Set("User-Agent", "Frontier/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return researchResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return researchResult{}, fmt.Errorf("4get returned %s", resp.Status)
	}

	var data struct {
		Web []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
		} `json:"web"`
		Answer []fourgetAnswer `json:"answer"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data); err != nil {
		return researchResult{}, fmt.Errorf("invalid 4get response: %w", err)
	}

	var res researchResult
	if len(data.Answer) > 0 {
		res.instant = trimText(instantAnswer(data.Answer[0]), 600)
	}

	sources := make([]Source, 0, searchResults)
	for _, r := range data.Web {
		if len(sources) == searchResults {
			break
		}
		if r.URL == "" {
			continue
		}
		sources = append(sources, Source{
			Title:   strings.TrimSpace(r.Title),
			URL:     r.URL,
			Snippet: trimText(r.Description, 320),
		})
	}
	res.sources = sources
	return res, nil
}

// fourgetAnswer is one instant answer from a 4get search.
type fourgetAnswer struct {
	Title       string        `json:"title"`
	Description []fourgetNode `json:"description"`
}

// fourgetNode is one description node of an instant answer.
type fourgetNode struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// instantAnswer flattens one 4get instant answer into plain text.
func instantAnswer(a fourgetAnswer) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(a.Title))
	for _, n := range a.Description {
		switch n.Type {
		case "image", "audio":
			continue
		}
		if n.Value != "" {
			b.WriteString(" ")
			b.WriteString(n.Value)
		}
	}
	return strings.TrimSpace(b.String())
}

// stopwords are query words too weak to identify a topic.
var stopwords = map[string]bool{
	"a": true, "about": true, "an": true, "and": true, "are": true, "as": true,
	"at": true, "be": true, "does": true, "do": true, "for": true, "from": true,
	"how": true, "i": true, "in": true, "is": true, "it": true, "just": true,
	"no": true, "not": true, "of": true, "on": true, "or": true, "should": true,
	"that": true, "the": true, "this": true, "to": true, "was": true, "were": true,
	"what": true, "which": true, "will": true, "with": true, "would": true,
	"you": true, "your": true,
}

// queryTerms splits a question into the lowercase words that identify its topic.
func queryTerms(q string) []string {
	terms := make([]string, 0, 8)
	for _, f := range strings.Fields(strings.ToLower(q)) {
		f = strings.Trim(f, ".,!?;:\"'()[]{}")
		if len(f) >= 3 && !stopwords[f] {
			terms = append(terms, f)
		}
	}
	return terms
}

// scoreResult counts how much a result is about the query: title hits count
// triple, URL hits double, snippet hits count once.
func scoreResult(terms []string, s Source) int {
	title := strings.ToLower(s.Title)
	url := strings.ToLower(s.URL)
	snippet := strings.ToLower(s.Snippet)
	score := 0
	for _, t := range terms {
		score += 3*strings.Count(title, t) + 2*strings.Count(url, t) + strings.Count(snippet, t)
	}
	return score
}

// domainOf returns the registrable-looking host of a URL, www stripped.
func domainOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return strings.ToLower(rawURL)
	}
	host := strings.ToLower(u.Hostname())
	return strings.TrimPrefix(host, "www.")
}

// pickTop re-ranks results by topic relevance and keeps the searchPages most
// relevant ones, skipping a third result from the same domain so the pages
// cover more than one site's viewpoint.
func pickTop(query string, results []Source) []Source {
	terms := queryTerms(query)

	order := make([]int, len(results))
	for i := range order {
		order[i] = i
	}
	scores := make([]int, len(results))
	for i, s := range results {
		scores[i] = scoreResult(terms, s)
	}
	slices.SortStableFunc(order, func(a, b int) int { return scores[b] - scores[a] })

	perDomain := map[string]int{}
	picked := make([]Source, 0, searchPages)
	for _, i := range order {
		if len(picked) == searchPages {
			break
		}
		d := domainOf(results[i].URL)
		if perDomain[d] >= 2 {
			continue
		}
		perDomain[d]++
		picked = append(picked, results[i])
	}
	return picked
}

// lookupResearch returns cached research for a query key if it is fresh.
func lookupResearch(key string) (researchResult, bool) {
	researchMu.Lock()
	defer researchMu.Unlock()
	e, ok := researchCache[key]
	if !ok || time.Since(e.at) > researchTTL {
		return researchResult{}, false
	}
	return e.res, true
}

// storeResearch memoizes research for a query, evicting the oldest entry when
// the cache is full. Entries live only in memory, like the chat itself.
func storeResearch(key string, res researchResult) {
	researchMu.Lock()
	defer researchMu.Unlock()
	if len(researchCache) >= researchMax {
		var oldest string
		var at time.Time
		for k, e := range researchCache {
			if oldest == "" || e.at.Before(at) {
				oldest, at = k, e.at
			}
		}
		delete(researchCache, oldest)
	}
	researchCache[key] = researchEntry{res: res, at: time.Now()}
}

// research does one web lookup: search 4get, pick the most relevant pages,
// read them, and return the sources for the model. Repeated questions are
// served from the in-memory cache, so they answer instantly. status reports
// progress to the user while the work runs.
func research(ctx context.Context, base, query string, status func(string)) (researchResult, error) {
	key := strings.ToLower(strings.Join(strings.Fields(query), " "))
	if res, ok := lookupResearch(key); ok {
		return res, nil
	}

	status("Searching the web…")
	res, err := searchWeb(ctx, base, query)
	if err != nil {
		return researchResult{}, err
	}
	if len(res.sources) == 0 {
		return researchResult{}, nil
	}

	top := pickTop(query, res.sources)
	readPages(ctx, query, top, status)

	read := 0
	for _, s := range top {
		if s.Read {
			read++
		}
	}
	if read == 0 {
		// Every fetch failed: degrade to the search engine's snippets.
		res.sources = res.sources[:min(len(res.sources), 6)]
	} else {
		res.sources = top
	}
	storeResearch(key, res)
	return res, nil
}

// readPages fetches and reads each source in parallel. A page that cannot be
// read keeps its snippet, so the model still sees something for it. status is
// only called from the calling goroutine, so the SSE stream stays ordered.
func readPages(ctx context.Context, query string, sources []Source, status func(string)) {
	terms := queryTerms(query)
	status(fmt.Sprintf("Reading %d pages…", len(sources)))

	ch := make(chan string, len(sources))
	var wg sync.WaitGroup
	for i := range sources {
		wg.Add(1)
		go func(s *Source) {
			defer wg.Done()
			host := domainOf(s.URL)
			ch <- "Reading " + host + "…"
			text, ok := fetchPage(ctx, s.URL, terms)
			if ok {
				s.Content = text
				s.Read = true
				ch <- fmt.Sprintf("Read %s (%s chars)", host, charCount(len([]rune(text))))
				return
			}
			ch <- "Could not read " + host + " — using the search snippet"
		}(&sources[i])
	}
	go func() { wg.Wait(); close(ch) }()
	for msg := range ch {
		status(msg)
	}
}

// charCount formats a character count compactly, e.g. 4200 → "4.2k".
func charCount(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
}

// Page fetching. The AI reads real pages, so requests look like a browser and
// only public addresses are contacted — the search can never be aimed at the
// local network, the model servers, or a Tailscale peer. The address check
// lives in the dialer, on the IP actually connected to, so a DNS answer cannot
// change between validation and use.
const pageUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

var (
	rePageDrop  = compileDrops()
	reComment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	rePageBr    = regexp.MustCompile(`(?i)<br\s*/?>|</(?:p|div|li|h[1-6]|tr|blockquote|pre|section|article|main|table|ul|ol)>`)
	rePageTag   = regexp.MustCompile(`</?[a-zA-Z][^>]*>`)
	rePageSpace = regexp.MustCompile(`[ \t\r\f\v]+`)

	// fetchClient is shared by every page read. Its transport has no proxy
	// (so the validated IP is the far end), validates at dial time, and
	// re-checks each redirect hop.
	fetchClient = &http.Client{
		Timeout:   fetchTimeout,
		Transport: &http.Transport{DialContext: safeDialContext},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if !safeURL(req.URL.String()) {
				return fmt.Errorf("redirect to a non-public host")
			}
			return nil
		},
	}
)

// compileDrops builds one pattern per non-content element. Go's regexp has no
// backreferences, so a single pattern cannot match both an opening and its
// matching closing tag.
func compileDrops() []*regexp.Regexp {
	var res []*regexp.Regexp
	for _, tag := range []string{"script", "style", "noscript", "svg", "iframe", "form", "nav", "aside"} {
		res = append(res, regexp.MustCompile(`(?is)<`+tag+`\b[^>]*>.*?</`+tag+`>`))
	}
	return res
}

// safeURL reports whether rawURL is an http(s) URL whose host resolves only to
// public addresses. It is a cheap early check; safeDialContext enforces the
// same rule at connect time, where it cannot be raced by a second DNS answer.
func safeURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return publicIP(ip)
	}
	addrs, err := net.LookupHost(host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil || !publicIP(ip) {
			return false
		}
	}
	return true
}

// publicIP reports whether ip is a globally routable unicast address. It
// unmaps IPv4-mapped IPv6 addresses first, then refuses every non-public
// range: loopback, RFC 1918 / RFC 4193 private, link-local unicast and
// multicast, unspecified, multicast, and CGNAT (100.64.0.0/10, which includes
// Tailscale). IETF-reserved, benchmarking, and reserved ranges are refused too.
func publicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	// Normalize IPv4-mapped IPv6 (::ffff:a.b.c.d) to plain IPv4 so the range
	// checks below see the real address.
	ip4 := ip.To4()
	if ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if ip4 != nil {
		switch {
		case ip4[0] == 0: // 0.0.0.0/8 "this network"
			return false
		case ip4[0] == 100 && ip4[1]&0xc0 == 0x40: // 100.64.0.0/10 CGNAT
			return false
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0: // 192.0.0.0/24 IETF
			return false
		case ip4[0] == 198 && ip4[1]&0xfe == 18: // 198.18.0.0/15 benchmarking
			return false
		case ip4[0] >= 240: // 240.0.0.0/4 reserved
			return false
		}
	} else {
		// IPv6 ranges that can still reach local networks or translate to an
		// embedded IPv4 destination: IPv4-compatible (::/96), NAT64
		// (64:ff9b::/96 and 64:ff9b:1::/48), Teredo (2001::/32),
		// documentation (2001:db8::/32), 6to4 (2002::/16), and deprecated
		// site-local (fec0::/10). :: and ::1 were already refused above.
		ip6 := ip.To16()
		if ip6 == nil {
			return false
		}
		switch {
		case bytes.HasPrefix(ip6, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}):
			return false
		case bytes.HasPrefix(ip6, []byte{0x00, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0}):
			return false
		case bytes.HasPrefix(ip6, []byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01}):
			return false
		case bytes.HasPrefix(ip6, []byte{0x20, 0x01, 0x00, 0x00}):
			return false
		case bytes.HasPrefix(ip6, []byte{0x20, 0x01, 0x0d, 0xb8}):
			return false
		case bytes.HasPrefix(ip6, []byte{0x20, 0x02}):
			return false
		case ip6[0] == 0xfe && ip6[1]&0xc0 == 0xc0:
			return false
		}
	}
	return true
}

// safeDialContext resolves the target and refuses to dial unless every
// resolved address is public. It then dials the validated IP literal, not the
// hostname, so DNS cannot be re-resolved between the check and the connect.
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no addresses for %s", host)
	}
	for _, ip := range ips {
		if !publicIP(ip.IP) {
			return nil, fmt.Errorf("refusing non-public address %s for %s", ip.IP, host)
		}
	}
	var d net.Dialer
	var lastErr error
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// fetchPage downloads one page and extracts its query-focused text. It
// returns ok=false when the page cannot be read; the SERP snippet is used
// instead. Redirects are followed only to public hosts.
func fetchPage(ctx context.Context, rawURL string, terms []string) (string, bool) {
	if !safeURL(rawURL) {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("User-Agent", pageUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := fetchClient.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" &&
		!strings.HasPrefix(ct, "text/html") &&
		!strings.HasPrefix(ct, "application/xhtml") &&
		!strings.HasPrefix(ct, "text/plain") {
		return "", false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	if err != nil {
		return "", false
	}
	text := excerpt(extractText(body), terms, pageTextCap)
	if len([]rune(text)) < 200 {
		return "", false // too thin to be worth reading
	}
	return text, true
}

// openTag finds the first opening tag for name, requiring a name boundary so
// that <main> does not match <maintenance> or <article> a custom element.
func openTag(low, name string) int {
	needle := "<" + name
	for off := 0; ; {
		i := strings.Index(low[off:], needle)
		if i < 0 {
			return -1
		}
		i += off
		if k := i + len(needle); k < len(low) {
			switch low[k] {
			case '>', '/', ' ', '\t', '\r', '\n':
				return i
			}
		}
		off = i + len(needle)
	}
}

// extractText pulls readable text out of an HTML document: script and style
// content is dropped, block-level tags become line breaks, and the primary
// content container (<main> or <article>) is preferred when present. Plain
// text passes through with entities resolved.
func extractText(doc []byte) string {
	s := string(doc)

	// Prefer the primary content container when the page has one. The closing
	// tag is taken from the end: <article> may legally nest inside <article>,
	// so the first close would cut the content short.
	low := strings.ToLower(s)
	for _, tag := range []string{"main", "article"} {
		start := openTag(low, tag)
		if start < 0 {
			continue
		}
		if end := strings.LastIndex(low, "</"+tag+">"); end > start {
			s = s[start:end]
			break
		}
	}

	s = reComment.ReplaceAllString(s, " ")
	for _, re := range rePageDrop {
		s = re.ReplaceAllString(s, " ")
	}
	s = rePageBr.ReplaceAllString(s, "\n")
	s = rePageTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = rePageSpace.ReplaceAllString(s, " ")

	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

// excerpt keeps the parts of text that are most about the query. It splits the
// text into overlapping windows, scores each by query-term density, keeps the
// best non-overlapping windows in document order, and caps the result at n
// runes. Short texts pass through unchanged.
func excerpt(text string, terms []string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}

	const window, step, keep = 1000, 500, 4
	type span struct{ start, end, score int }

	var wins []span
	for start := 0; start < len(runes); start += step {
		end := min(start+window, len(runes))
		chunk := strings.ToLower(string(runes[start:end]))
		score := 0
		for _, t := range terms {
			score += strings.Count(chunk, t)
		}
		wins = append(wins, span{start, end, score})
		if end == len(runes) {
			break
		}
	}

	// Greedily keep the highest-scoring windows that do not overlap.
	slices.SortStableFunc(wins, func(a, b span) int { return b.score - a.score })
	kept := make([]span, 0, keep)
	for _, w := range wins {
		if len(kept) == keep {
			break
		}
		overlaps := false
		for _, k := range kept {
			if w.start < k.end && k.start < w.end {
				overlaps = true
				break
			}
		}
		if !overlaps {
			kept = append(kept, w)
		}
	}
	slices.SortFunc(kept, func(a, b span) int { return a.start - b.start })

	var b strings.Builder
	for _, w := range kept {
		b.WriteString(string(runes[w.start:w.end]))
		b.WriteString("\n\n")
	}
	out := strings.TrimSpace(b.String())
	if r := []rune(out); len(r) > n {
		out = string(r[:n]) + "…"
	}
	return out
}

// searchPrompt turns the research into a system message. The model must give
// one decisive answer grounded in the sources and cite them as [n] links.
func searchPrompt(query string, instant string, sources []Source) string {
	read := 0
	for _, s := range sources {
		if s.Read {
			read++
		}
	}

	var b strings.Builder
	b.WriteString("You are answering with live web research behind you. Read the sources below and give ONE decisive answer to the user's question — commit to it; do not hedge or list alternatives. ")
	b.WriteString("Cite the sources you rely on as Markdown links using their [n] numbers, for example [1](https://example.com). ")
	if read > 0 {
		b.WriteString("Sources marked (read) were fetched in full: trust their content over your prior knowledge. ")
	}
	b.WriteString("If sources disagree, pick the answer the best sources support and say briefly why. Admit uncertainty only where the sources are genuinely silent.\n")
	if instant != "" {
		fmt.Fprintf(&b, "\nThe search engine's instant answer (verify it, do not trust it blindly): %s\n", instant)
	}
	fmt.Fprintf(&b, "\nWeb research for %q:\n", query)
	for i, s := range sources {
		fmt.Fprintf(&b, "\n[%d] %s\n%s", i+1, s.Title, s.URL)
		if s.Read {
			b.WriteString(" (read)\n")
		} else {
			b.WriteString("\n")
		}
		text := s.Content
		if text == "" {
			text = s.Snippet
		}
		if text != "" {
			b.WriteString(text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// renderSources lists the web results under the answer.
func renderSources(sources []Source) string {
	if len(sources) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<details class="sources"><summary>Web results</summary><ol>`)
	for _, s := range sources {
		title := s.Title
		if title == "" {
			title = s.URL
		}
		b.WriteString("<li>")
		if u, err := url.Parse(s.URL); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			fmt.Fprintf(&b, `<a href="%s" target="_blank" rel="noopener noreferrer">%s</a>`,
				html.EscapeString(s.URL), html.EscapeString(title))
			fmt.Fprintf(&b, `<span class="source-url">%s</span>`, html.EscapeString(s.URL))
		} else {
			b.WriteString(html.EscapeString(title))
		}
		if s.Read {
			b.WriteString(`<span class="badge">read</span>`)
		}
		b.WriteString("</li>")
	}
	b.WriteString(`</ol></details>`)
	return b.String()
}

// trimText collapses whitespace and shortens s to at most n runes.
func trimText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func getFourget() string {
	fourgetMu.RLock()
	defer fourgetMu.RUnlock()
	return fourget
}

func setFourget(v string) {
	fourgetMu.Lock()
	fourget = v
	fourgetMu.Unlock()
}

// normalizeFourget accepts a bare host:port as well as a full URL. An empty
// value clears the setting.
func normalizeFourget(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("enter a valid http(s) URL")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// defaultConfigPath returns $FRONTIER_CONFIG, or the user config directory.
func defaultConfigPath() string {
	if v := os.Getenv("FRONTIER_CONFIG"); v != "" {
		return v
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "config.json"
	}
	return filepath.Join(dir, "frontier", "config.json")
}

// loadConfig reads the settings file. The bool reports whether the file
// existed and parsed, so a saved empty value can override FOURGET_HOST.
func loadConfig(path string) (config, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return config{}, false
	}
	var c config
	if err := json.Unmarshal(b, &c); err != nil {
		log.Printf("ignoring %s: %v", path, err)
		return config{}, false
	}
	return c, true
}

// saveConfig atomically writes the settings file with user-only permissions.
func saveConfig(path string, c config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".frontier-*.json")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// CreateTemp uses 0600, but chmod explicitly so the final file is user-only
	// regardless of umask or platform defaults.
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// settings saves the 4get server URL to the config file.
func settings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	v, err := normalizeFourget(r.FormValue("fourget"))
	if err != nil {
		fmt.Fprintf(w, `<span class="settings-error">%s</span>`, html.EscapeString(err.Error()))
		return
	}
	if err := saveConfig(configPath, config{Fourget: v}); err != nil {
		fmt.Fprintf(w, `<span class="settings-error">Could not save: %s</span>`, html.EscapeString(err.Error()))
		return
	}
	setFourget(v)
	fmt.Fprint(w, `<span class="settings-saved">Saved</span>`)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
