package bonya

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// modelServer is a fake endpoint URL: it records requests and answers from
// a handler.
type modelServer struct {
	mu   sync.Mutex
	reqs []modelRequest
	srv  *httptest.Server
}

type modelRequest struct {
	method, path, auth string
	headers            http.Header
	body               map[string]any
}

func newModelServer(t *testing.T, answer func(w http.ResponseWriter, r modelRequest, n int)) *modelServer {
	t.Helper()
	m := &modelServer{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		req := modelRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), headers: r.Header.Clone(), body: body}
		m.mu.Lock()
		m.reqs = append(m.reqs, req)
		n := len(m.reqs)
		m.mu.Unlock()
		answer(w, req, n)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *modelServer) requests() []modelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]modelRequest(nil), m.reqs...)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func chatAnswer(text string) string {
	return `{"id":"c1","model":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"` + text +
		`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
}

// modelAndChat answers /v1/models with "chat" and every chat with answers in turn.
func modelAndChat(answers ...string) func(http.ResponseWriter, modelRequest, int) {
	turn := 0
	var mu sync.Mutex
	return func(w http.ResponseWriter, r modelRequest, _ int) {
		switch r.path {
		case "/v1/models":
			writeJSON(w, 200, `{"object":"list","data":[{"id":"chat","object":"model"}]}`)
		case "/v1/chat/completions":
			mu.Lock()
			text := answers[turn%len(answers)]
			turn++
			mu.Unlock()
			writeJSON(w, 200, chatAnswer(text))
		default:
			writeJSON(w, 404, `{"error":{"message":"no","type":"bonya_error","code":"not_found"}}`)
		}
	}
}

func TestNewInferenceValidates(t *testing.T) {
	for _, u := range []string{"", "ftp://x/v1", "http://example.com/v1", "not a url"} {
		if _, err := NewInference(u, "k"); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%q: err = %v", u, err)
		}
	}
	i, err := NewInference("https://chat-abc123.run.example/", "k")
	if err != nil || i.baseURL.String() != "https://chat-abc123.run.example/v1" {
		t.Fatalf("base %v %v", i, err)
	}
}

func TestAsk(t *testing.T) {
	m := newModelServer(t, modelAndChat("Hi there"))
	ai, err := NewInference(m.srv.URL+"/v1", "bep_key")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	answer, err := ai.Ask(ctx, "Hello")
	if err != nil || answer != "Hi there" {
		t.Fatalf("ask %q %v", answer, err)
	}
	if _, err := ai.Ask(ctx, "Again"); err != nil {
		t.Fatal(err)
	}
	reqs := m.requests()
	// The model name is asked for once, then reused.
	if len(reqs) != 3 || reqs[0].path != "/v1/models" || reqs[1].path != "/v1/chat/completions" || reqs[2].path != "/v1/chat/completions" {
		t.Fatalf("requests %+v", reqs)
	}
	chat := reqs[1]
	if chat.auth != "Bearer bep_key" || chat.method != "POST" {
		t.Fatalf("auth %q method %s", chat.auth, chat.method)
	}
	if chat.headers.Get(organizationHeader) != "" {
		t.Fatal("inference sent a Bonya header")
	}
	msgs := chat.body["messages"].([]any)
	if chat.body["model"] != "chat" || len(msgs) != 1 || msgs[0].(map[string]any)["content"] != "Hello" || chat.body["stream"] != nil {
		t.Fatalf("body %v", chat.body)
	}
}

func TestInferenceKeyFromEnvAndPublic(t *testing.T) {
	m := newModelServer(t, modelAndChat("ok"))
	t.Setenv(EndpointKeyEnv, "bep_env")
	ai, _ := NewInference(m.srv.URL+"/v1", "", WithInferenceModel("chat"))
	if _, err := ai.Ask(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if got := m.requests()[0].auth; got != "Bearer bep_env" {
		t.Fatalf("auth %q", got)
	}
	t.Setenv(EndpointKeyEnv, "")
	public, _ := NewInference(m.srv.URL+"/v1", "", WithInferenceModel("chat"))
	if _, err := public.Ask(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if got := m.requests()[1].auth; got != "" {
		t.Fatalf("public endpoint sent auth %q", got)
	}
}

func TestClientInferenceByName(t *testing.T) {
	m := newModelServer(t, modelAndChat("from the model"))
	_, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/endpoints": {body: `{"endpoints":[{"id":"ep-1","name":"other","url":"https://x.example/v1"},
			{"id":"ep-2","name":"chat","url":"` + m.srv.URL + `/v1"}]}`},
	})
	ctx := context.Background()
	for _, ref := range []string{"chat", "ep-2"} {
		ai, err := c.Inference(ctx, ref, "bep_k")
		if err != nil {
			t.Fatal(err)
		}
		answer, err := ai.Ask(ctx, "hi")
		if err != nil || answer != "from the model" {
			t.Fatalf("%s: %q %v", ref, answer, err)
		}
	}
	for _, r := range m.requests() {
		if r.path == "/v1/models" {
			t.Fatal("the model name was known from the endpoint, but was asked for")
		}
		if r.auth != "Bearer bep_k" {
			t.Fatalf("auth %q (the Bonya API key must never reach the endpoint)", r.auth)
		}
	}
	if _, err := c.Inference(ctx, "missing", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing endpoint: %v", err)
	}
}

func sse(events ...string) string {
	return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
}

func chunk(text string) string {
	return `{"id":"c1","choices":[{"index":0,"delta":{"content":"` + text + `"},"finish_reason":null}]}`
}

func streamServer(t *testing.T, body string) *Inference {
	m := newModelServer(t, func(w http.ResponseWriter, r modelRequest, _ int) {
		if r.body["stream"] != true {
			writeJSON(w, 400, `{"error":{"message":"expected stream"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	})
	ai, err := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("chat"))
	if err != nil {
		t.Fatal(err)
	}
	return ai
}

func collectText(seq func(func(string, error) bool)) (string, error) {
	var b strings.Builder
	for text, err := range seq {
		if err != nil {
			return b.String(), err
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

func TestAskStream(t *testing.T) {
	ctx := context.Background()
	ai := streamServer(t, sse(chunk("Hel"), chunk("lo"), `{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]"))
	text, err := collectText(ai.AskStream(ctx, "hi"))
	if err != nil || text != "Hello" {
		t.Fatalf("stream %q %v", text, err)
	}

	ai = streamServer(t, sse(chunk("Hel")))
	if _, err := collectText(ai.AskStream(ctx, "hi")); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "ended before") {
		t.Fatalf("cut-off stream: %v", err)
	}

	ai = streamServer(t, sse(chunk("Hel"), `{"error":{"message":"out of memory","type":"InternalServerError","code":500}}`))
	if _, err := collectText(ai.AskStream(ctx, "hi")); err == nil || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("error event: %v", err)
	}
}

func TestConversationKeepsContext(t *testing.T) {
	m := newModelServer(t, modelAndChat("first answer", "second answer"))
	ai, _ := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("chat"))
	ctx := context.Background()
	chat := ai.Conversation("You know the docs: X=1")
	if a, err := chat.Ask(ctx, "What is X?"); err != nil || a != "first answer" {
		t.Fatalf("turn 1 %q %v", a, err)
	}
	if a, err := chat.Ask(ctx, "And doubled?"); err != nil || a != "second answer" {
		t.Fatalf("turn 2 %q %v", a, err)
	}
	reqs := m.requests()
	sent := reqs[len(reqs)-1].body["messages"].([]any)
	want := [][2]string{{"system", "You know the docs: X=1"}, {"user", "What is X?"}, {"assistant", "first answer"}, {"user", "And doubled?"}}
	if len(sent) != len(want) {
		t.Fatalf("sent %d messages: %v", len(sent), sent)
	}
	for i, w := range want {
		msg := sent[i].(map[string]any)
		if msg["role"] != w[0] || msg["content"] != w[1] {
			t.Fatalf("message %d = %v, want %v", i, msg, w)
		}
	}
	if got := len(chat.Messages()); got != 5 {
		t.Fatalf("history has %d messages", got)
	}
	chat.Reset()
	if msgs := chat.Messages(); len(msgs) != 1 || msgs[0].Role != "system" {
		t.Fatalf("after reset %v", msgs)
	}
	chat.Add(ChatMessage{Role: "user", Content: "Earlier: I am Sam"}, ChatMessage{Role: "assistant", Content: "Hi Sam"})
	if len(chat.Messages()) != 3 {
		t.Fatal("Add did not add")
	}

	// A failed turn leaves the conversation as it was.
	bad := newModelServer(t, func(w http.ResponseWriter, _ modelRequest, _ int) {
		writeJSON(w, 400, `{"object":"error","message":"too long","type":"BadRequestError","code":400}`)
	})
	ai2, _ := NewInference(bad.srv.URL+"/v1", "k", WithInferenceModel("chat"))
	c2 := ai2.Conversation("")
	if _, err := c2.Ask(ctx, "x"); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("flat model error: %v", err)
	}
	if len(c2.Messages()) != 0 {
		t.Fatal("a failed turn joined the conversation")
	}
}

func TestConversationStreamKeepsContext(t *testing.T) {
	ai := streamServer(t, sse(chunk("Hel"), chunk("lo"), "[DONE]"))
	chat := ai.Conversation("")
	if text, err := collectText(chat.AskStream(context.Background(), "hi")); err != nil || text != "Hello" {
		t.Fatalf("%q %v", text, err)
	}
	msgs := chat.Messages()
	if len(msgs) != 2 || msgs[1].Role != "assistant" || msgs[1].Text() != "Hello" {
		t.Fatalf("history %v", msgs)
	}
}

func TestEmbedAndExtra(t *testing.T) {
	m := newModelServer(t, func(w http.ResponseWriter, r modelRequest, _ int) {
		switch r.path {
		case "/v1/embeddings":
			writeJSON(w, 200, `{"model":"emb","data":[{"index":1,"embedding":[0.2]},{"index":0,"embedding":[0.1]}]}`)
		default:
			writeJSON(w, 200, chatAnswer("ok"))
		}
	})
	ai, _ := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("emb"))
	ctx := context.Background()
	vectors, err := ai.Embed(ctx, "a", "b")
	if err != nil || len(vectors) != 2 || vectors[0][0] != 0.1 || vectors[1][0] != 0.2 {
		t.Fatalf("embed %v %v", vectors, err)
	}
	if body := m.requests()[0].body; body["model"] != "emb" || len(body["input"].([]any)) != 2 {
		t.Fatalf("embed body %v", body)
	}

	temp := 0.2
	_, err = ai.Chat(ctx, ChatRequest{
		Messages:  []ChatMessage{{Role: "system", Content: "s"}, {Role: "user", Content: "u"}},
		MaxTokens: 100, Temperature: &temp,
		Extra: map[string]any{"response_format": map[string]any{"type": "json_object"}, "stream": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := m.requests()[1].body
	if body["max_tokens"] != float64(100) || body["temperature"] != 0.2 || body["response_format"] == nil || body["stream"] != nil {
		t.Fatalf("chat body %v", body)
	}
}

func TestInferenceErrorsAndRetries(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		status   int
		body     string
		kind     error
		code     string
		attempts int
	}{
		{"bad key", 401, `{"error":{"message":"send an endpoint key","type":"bonya_error","code":"invalid_api_key"}}`, ErrUnauthenticated, "invalid_api_key", 1},
		{"stopped", 503, `{"error":{"message":"the endpoint is stopped","type":"bonya_error","code":"endpoint_stopped"}}`, ErrConflict, "endpoint_stopped", 1},
		{"replica died", 502, `{"error":{"message":"the replica stopped","type":"bonya_error","code":"replica_failed"}}`, ErrUnavailable, "replica_failed", 1},
		{"not ready", 503, `{"error":{"message":"loading","type":"bonya_error","code":"endpoint_not_ready"}}`, ErrUnavailable, "endpoint_not_ready", 2},
		{"busy", 503, `{"error":{"message":"too many","type":"bonya_error","code":"too_many_requests"}}`, ErrRateLimited, "too_many_requests", 2},
	}
	for _, tc := range cases {
		m := newModelServer(t, func(w http.ResponseWriter, _ modelRequest, _ int) {
			w.Header().Set("Retry-After", "0")
			writeJSON(w, tc.status, tc.body)
		})
		ai, _ := NewInference(m.srv.URL+"/v1", "bep_secret", WithInferenceModel("chat"), WithInferenceMaxRetries(1))
		_, err := ai.Ask(ctx, "hi")
		var e *Error
		if !errors.As(err, &e) || !errors.Is(err, tc.kind) || e.Code != tc.code {
			t.Errorf("%s: err = %#v", tc.name, err)
		}
		if strings.Contains(err.Error(), "bep_secret") {
			t.Errorf("%s: the key leaked into the error", tc.name)
		}
		if got := len(m.requests()); got != tc.attempts {
			t.Errorf("%s: %d attempts, want %d", tc.name, got, tc.attempts)
		}
	}

	// A refusal before the model followed by success is retried through.
	m := newModelServer(t, func(w http.ResponseWriter, _ modelRequest, n int) {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			writeJSON(w, 503, `{"error":{"message":"loading","type":"bonya_error","code":"endpoint_not_ready"}}`)
			return
		}
		writeJSON(w, 200, chatAnswer("ready now"))
	})
	ai, _ := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("chat"))
	if a, err := ai.Ask(ctx, "hi"); err != nil || a != "ready now" {
		t.Fatalf("retry %q %v", a, err)
	}
}

func TestModelLookupRetriesAfterFailure(t *testing.T) {
	m := newModelServer(t, func(w http.ResponseWriter, r modelRequest, n int) {
		if n == 1 {
			writeJSON(w, 502, `{"error":{"message":"replica died","type":"bonya_error","code":"replica_failed"}}`)
			return
		}
		modelAndChat("ok")(w, r, n)
	})
	ai, _ := NewInference(m.srv.URL+"/v1", "k")
	if _, err := ai.Ask(context.Background(), "hi"); err == nil {
		t.Fatal("expected the first lookup to fail")
	}
	if a, err := ai.Ask(context.Background(), "hi"); err != nil || a != "ok" {
		t.Fatalf("second try %q %v", a, err)
	}
}

func TestEndpointOpenAIConfig(t *testing.T) {
	e := Endpoint{Name: "chat", URL: "https://chat-abc123.run.example/v1"}
	if cfg := e.OpenAI(); cfg.BaseURL != e.URL || cfg.Model != "chat" {
		t.Fatalf("%+v", cfg)
	}
}

func TestFindEndpointPrefersID(t *testing.T) {
	_, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/endpoints": {body: `{"endpoints":[{"id":"ep-new","name":"ep-old","url":"https://a.example/v1"},
			{"id":"ep-old","name":"first","url":"https://b.example/v1"}]}`},
	})
	e, err := c.FindEndpoint(context.Background(), "ep-old")
	if err != nil || e.Name != "first" {
		t.Fatalf("found %+v %v", e, err)
	}
}

func TestModelLookupDoesNotBlockOtherCalls(t *testing.T) {
	release := make(chan struct{})
	m := newModelServer(t, func(w http.ResponseWriter, r modelRequest, n int) {
		if r.path == "/v1/models" && n == 1 {
			<-release // the first lookup hangs
		}
		modelAndChat("ok")(w, r, n)
	})
	defer close(release)
	ai, _ := NewInference(m.srv.URL+"/v1", "k")
	hung, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _ = ai.Ask(hung, "first") }()
	for len(m.requests()) == 0 {
		runtime.Gosched()
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if a, err := ai.Ask(ctx, "second"); err != nil || a != "ok" {
		t.Fatalf("second caller %q %v", a, err)
	}
}

func TestEmbedOrderFallbackAndCount(t *testing.T) {
	answer := `{"data":[{"embedding":[1]},{"embedding":[2]}]}` // no indexes
	m := newModelServer(t, func(w http.ResponseWriter, _ modelRequest, _ int) { writeJSON(w, 200, answer) })
	ai, _ := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("emb"))
	v, err := ai.Embed(context.Background(), "a", "b")
	if err != nil || v[0][0] != 1 || v[1][0] != 2 {
		t.Fatalf("fallback %v %v", v, err)
	}
	if _, err := ai.Embed(context.Background(), "a", "b", "c"); !errors.Is(err, ErrInternal) {
		t.Fatalf("count mismatch: %v", err)
	}
}

func TestDoKeepsQuery(t *testing.T) {
	m := newModelServer(t, func(w http.ResponseWriter, _ modelRequest, _ int) { writeJSON(w, 200, `{}`) })
	var gotQuery string
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Path + "?" + r.URL.RawQuery
		writeJSON(w, 200, `{}`)
	})
	ai, _ := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("m"))
	resp, err := ai.Do(context.Background(), http.MethodGet, "/files?purpose=batch", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotQuery != "/v1/files?purpose=batch" {
		t.Fatalf("sent %q", gotQuery)
	}
	if _, err := ai.Do(context.Background(), http.MethodGet, "https://evil.example/x", nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("absolute path: %v", err)
	}
}

func TestConversationKeepsToolCalls(t *testing.T) {
	m := newModelServer(t, func(w http.ResponseWriter, _ modelRequest, _ int) {
		writeJSON(w, 200, `{"choices":[{"index":0,"message":{"role":"assistant","content":null,
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
	})
	ai, _ := NewInference(m.srv.URL+"/v1", "k", WithInferenceModel("m"))
	chat := ai.Conversation("")
	if _, err := chat.Ask(context.Background(), "use the tool"); err != nil {
		t.Fatal(err)
	}
	msgs := chat.Messages()
	if len(msgs) != 2 || !strings.Contains(string(msgs[1].ToolCalls), "call_1") {
		t.Fatalf("history %+v", msgs)
	}
}
