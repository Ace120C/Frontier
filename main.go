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
	md     = goldmark.New(goldmark.WithExtensions(extension.GFM))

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
	mux.HandleFunc("POST /api/settings", settings)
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

	// When search is enabled, fetch 4get results first and give them to the
	// model as a system message. The results are not stored in history, so a
	// later turn searches only for its own question.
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
			send(w, fl, "status", "Searching the web…")
			var err error
			sources, err = searchWeb(r.Context(), base, query)
			switch {
			case err != nil:
				send(w, fl, "status", "Web search failed: "+err.Error())
			case len(sources) == 0:
				send(w, fl, "status", "No web results found.")
			default:
				messages = append([]Message{{Role: "system", Content: searchPrompt(query, sources)}}, p.messages...)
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
// true when it sees the [DONE] sentinel.
func readLlama(body io.Reader, answer, reasoning *strings.Builder, w http.ResponseWriter, fl http.Flusher) bool {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		data, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "data:")
		if !ok {
			continue
		}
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
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			continue
		}
		if c.Error != nil {
			send(w, fl, "token", "\n\n⚠ "+c.Error.Message)
			return false
		}
		if len(c.Choices) == 0 {
			continue
		}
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
	return false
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
// the stream request and with it the model generation.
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
	var out bytes.Buffer
	if err := md.Convert([]byte(answer), &out); err != nil {
		out.Reset()
		out.WriteString("<p>")
		out.WriteString(html.EscapeString(answer))
		out.WriteString("</p>")
	}
	b.WriteString(`<div class="md">`)
	b.Write(out.Bytes())
	b.WriteString(`</div>`)
	b.WriteString(renderSources(sources))
	b.WriteString(`</div></div>`)
	return b.String()
}

// Source is one 4get web result.
type Source struct {
	Title   string
	URL     string
	Snippet string
}

// searchWeb asks a 4get server for web results.
func searchWeb(ctx context.Context, base, query string) ([]Source, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	endpoint := strings.TrimRight(base, "/") + "/api/v1/web?s=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Frontier/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("4get returned %s", resp.Status)
	}

	var data struct {
		Web []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
		} `json:"web"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data); err != nil {
		return nil, fmt.Errorf("invalid 4get response: %w", err)
	}

	sources := make([]Source, 0, len(data.Web))
	for _, r := range data.Web {
		if len(sources) == 6 {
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
	return sources, nil
}

// searchPrompt turns 4get results into a system message. The model is told to
// ground its answer in the results and cite the links it uses.
func searchPrompt(query string, sources []Source) string {
	var b strings.Builder
	b.WriteString("You have access to live web search results. Answer the user's question using the results below. Cite the sources you rely on as Markdown links. If the results do not contain the answer, say so instead of guessing.\n")
	fmt.Fprintf(&b, "\nWeb search results for %q:\n", query)
	for i, s := range sources {
		fmt.Fprintf(&b, "\n[%d] %s\n%s\n", i+1, s.Title, s.URL)
		if s.Snippet != "" {
			b.WriteString(s.Snippet)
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
