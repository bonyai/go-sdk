package bonya

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorded is one request the fake service received.
type recorded struct {
	method, path, query, idempotencyKey, auth, org string
	body                                           map[string]any
}

// fakeService answers each "METHOD /path" with a status and body and
// records what it received.
type fakeService struct {
	mu       sync.Mutex
	got      []recorded
	answers  map[string]fakeAnswer
	fallback fakeAnswer
}

type fakeAnswer struct {
	status      int
	contentType string
	body        string
}

func newFake(t *testing.T, answers map[string]fakeAnswer) (*fakeService, *Client) {
	t.Helper()
	f := &fakeService{answers: answers, fallback: fakeAnswer{status: 404, contentType: "text/plain", body: "404 page not found"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.got = append(f.got, recorded{
			method: r.Method, path: r.URL.EscapedPath(), query: r.URL.RawQuery,
			idempotencyKey: r.Header.Get(idempotencyHeader), auth: r.Header.Get("Authorization"),
			org: r.Header.Get(organizationHeader), body: body,
		})
		a, ok := f.answers[r.Method+" "+r.URL.EscapedPath()]
		f.mu.Unlock()
		if !ok {
			a = f.fallback
		}
		if a.contentType == "" {
			a.contentType = "application/json"
		}
		w.Header().Set("Content-Type", a.contentType)
		if a.status == 0 {
			a.status = http.StatusOK
		}
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(WithAPIKey("byk_test"), WithOrganizationID("org-1"), WithEndpoint(srv.URL), WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fakeService) last(t *testing.T) recorded {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) == 0 {
		t.Fatal("no request was sent")
	}
	return f.got[len(f.got)-1]
}

func (f *fakeService) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got)
}

func problemAnswer(status int, code, detail string) fakeAnswer {
	return fakeAnswer{status: status, contentType: "application/problem+json",
		body: `{"code":"` + code + `","title":"t","detail":"` + detail + `"}`}
}

const endpointJSON = `{"id":"ep-1","name":"chat","url":"https://chat-abc123.run.example/v1","state":"active",
"status":"ready","access":"key","kind":"chat","model_id":"qwen","repo":"Qwen/Qwen3-8B","revision":"main",
"license":"apache-2.0","max_context":8192,"gpu_type":"a10","gpu_count":2,"replicas":1,"ready_replicas":1,
"last_error":"oom once","created_at":"2026-12-01T10:00:00Z","updated_at":"2026-12-01T10:05:00Z"}`

func TestCreateEndpoint(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{
		"POST /v1/endpoints": {status: 201, body: strings.TrimSuffix(endpointJSON, "}") +
			`,"key":{"id":"key-1","name":"default","hint":"…a1b2","created_at":"2026-12-01T10:00:00Z","secret":"bep_secret"}}`},
	})
	ep, key, err := c.CreateEndpoint(context.Background(), CreateEndpointOptions{Name: "chat", ModelID: "qwen", Replicas: 2})
	if err != nil {
		t.Fatal(err)
	}
	got := f.last(t)
	if got.method != "POST" || got.path != "/v1/endpoints" {
		t.Fatalf("sent %s %s", got.method, got.path)
	}
	if got.idempotencyKey == "" {
		t.Fatal("create sent no Idempotency-Key")
	}
	if got.auth != "Bearer byk_test" || got.org != "org-1" {
		t.Fatalf("auth %q org %q", got.auth, got.org)
	}
	want := map[string]any{"name": "chat", "model_id": "qwen", "replicas": float64(2)}
	if len(got.body) != len(want) {
		t.Fatalf("body %v, want only %v (unset options must be left out)", got.body, want)
	}
	for k, v := range want {
		if got.body[k] != v {
			t.Fatalf("body[%s] = %v, want %v", k, got.body[k], v)
		}
	}
	if ep.ID != "ep-1" || ep.URL != "https://chat-abc123.run.example/v1" || ep.Access != EndpointAccessKey ||
		ep.GPUType != "a10" || ep.GPUCount != 2 || ep.ReadyReplicas != 1 || ep.LastError != "oom once" ||
		ep.MaxContext != 8192 || ep.CreatedAt.IsZero() {
		t.Fatalf("endpoint decoded as %+v", ep)
	}
	if key == nil || key.Secret != "bep_secret" || key.ID != "key-1" {
		t.Fatalf("key = %+v", key)
	}
}

func TestCreatePublicEndpointHasNoKey(t *testing.T) {
	_, c := newFake(t, map[string]fakeAnswer{
		"POST /v1/endpoints": {status: 201, body: strings.Replace(endpointJSON, `"access":"key"`, `"access":"public"`, 1)},
	})
	ep, key, err := c.CreateEndpoint(context.Background(), CreateEndpointOptions{
		Name: "chat", Repo: "Qwen/Qwen3-8B", Access: EndpointAccessPublic, IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if key != nil || ep.Access != EndpointAccessPublic {
		t.Fatalf("key %+v access %q", key, ep.Access)
	}
}

func TestCreateEndpointValidates(t *testing.T) {
	f, c := newFake(t, nil)
	for _, opts := range []CreateEndpointOptions{
		{ModelID: "m"},                          // no name
		{Name: "n"},                             // no model
		{Name: "n", ModelID: "m", Repo: "r"},    // both
		{Name: "n", ModelID: "m", Replicas: -1}, // negative
	} {
		if _, _, err := c.CreateEndpoint(context.Background(), opts); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%+v: err = %v", opts, err)
		}
	}
	if f.count() != 0 {
		t.Fatal("an invalid create reached the service")
	}
}

func TestEndpointCalls(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/endpoint-models":                    {body: `{"models":[{"id":"qwen","title":"Qwen","kind":"chat","repo":"Qwen/Qwen3-8B","gpu_type":"a10","gpu_count":1,"max_context":8192}]}`},
		"GET /v1/endpoint-models/search":             {body: `{"models":[{"repo":"a/b","downloads":5,"gated":true,"licensed":true}]}`},
		"POST /v1/endpoint-models/check":             {body: `{"repo":"a/b","revision":"abc","kind":"chat","setup":"a10x1","setups":[{"id":"a10x1","gpu_type":"a10","gpu_count":1,"fits":true,"available":false,"reason":"busy"}],"notes":["n"]}`},
		"GET /v1/endpoints":                          {body: `{"endpoints":[` + endpointJSON + `]}`},
		"GET /v1/endpoints/ep%2F1":                   {body: endpointJSON},
		"PATCH /v1/endpoints/ep-1":                   {body: endpointJSON},
		"DELETE /v1/endpoints/ep-1":                  {status: 204},
		"POST /v1/endpoints/ep-1/stop":               {body: strings.Replace(endpointJSON, `"state":"active"`, `"state":"stopped"`, 1)},
		"POST /v1/endpoints/ep-1/start":              {body: endpointJSON},
		"POST /v1/endpoints/ep-1/try":                {body: `{"answer":"hello"}`},
		"GET /v1/endpoints/ep-1/replicas":            {body: `{"replicas":[{"id":"r1","state":"ready","sandbox_id":"sb-1","step":"serving","created_at":"2026-12-01T10:00:00Z","ready_at":"2026-12-01T10:03:00Z"}]}`},
		"GET /v1/endpoints/ep-1/replicas/r1/logs":    {body: `{"log":"line"}`},
		"GET /v1/endpoints/ep-1/replicas/r1/metrics": {body: `{"running":1,"generated_tokens":42,"first_token_mean_ms":12.5}`},
		"GET /v1/endpoints/ep-1/keys":                {body: `{"keys":[{"id":"key-1","name":"default","hint":"a1b2","created_at":"2026-12-01T10:00:00Z"}]}`},
		"POST /v1/endpoints/ep-1/keys":               {status: 201, body: `{"id":"key-2","name":"ci","hint":"c3d4","created_at":"2026-12-01T10:00:00Z","secret":"bep_two"}`},
		"DELETE /v1/endpoints/ep-1/keys/key-1":       {status: 204},
	})
	ctx := context.Background()
	check := func(method, path, query string) recorded {
		t.Helper()
		got := f.last(t)
		if got.method != method || got.path != path || got.query != query {
			t.Fatalf("sent %s %s?%s, want %s %s?%s", got.method, got.path, got.query, method, path, query)
		}
		if got.auth != "Bearer byk_test" || got.org != "org-1" {
			t.Fatalf("auth %q org %q", got.auth, got.org)
		}
		return got
	}

	models, err := c.ListEndpointModels(ctx)
	if err != nil || len(models) != 1 || models[0].GPUCount != 1 || models[0].MaxContext != 8192 {
		t.Fatalf("models %+v %v", models, err)
	}
	check("GET", "/v1/endpoint-models", "")

	found, err := c.SearchEndpointModels(ctx, "qwen 3")
	if err != nil || len(found) != 1 || !found[0].Gated {
		t.Fatalf("search %+v %v", found, err)
	}
	check("GET", "/v1/endpoint-models/search", "q=qwen+3")

	fit, err := c.CheckEndpointModel(ctx, "a/b", "", "")
	if err != nil || fit.Setup != "a10x1" || len(fit.Setups) != 1 || fit.Setups[0].Reason != "busy" || !fit.Setups[0].Fits {
		t.Fatalf("check %+v %v", fit, err)
	}
	if got := check("POST", "/v1/endpoint-models/check", ""); len(got.body) != 1 || got.body["repo"] != "a/b" {
		t.Fatalf("check body %v", got.body)
	}

	list, err := c.ListEndpoints(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "ep-1" {
		t.Fatalf("list %+v %v", list, err)
	}
	check("GET", "/v1/endpoints", "")

	if _, err := c.GetEndpoint(ctx, "ep/1"); err != nil {
		t.Fatal(err)
	}
	check("GET", "/v1/endpoints/ep%2F1", "")

	replicas, access := 3, EndpointAccessPublic
	if _, err := c.UpdateEndpoint(ctx, "ep-1", UpdateEndpointOptions{Replicas: &replicas}); err != nil {
		t.Fatal(err)
	}
	if got := check("PATCH", "/v1/endpoints/ep-1", ""); len(got.body) != 1 || got.body["replicas"] != float64(3) {
		t.Fatalf("update body %v", got.body)
	}
	if _, err := c.UpdateEndpoint(ctx, "ep-1", UpdateEndpointOptions{Access: &access}); err != nil {
		t.Fatal(err)
	}
	if got := check("PATCH", "/v1/endpoints/ep-1", ""); len(got.body) != 1 || got.body["access"] != "public" {
		t.Fatalf("update body %v", got.body)
	}
	if _, err := c.UpdateEndpoint(ctx, "ep-1", UpdateEndpointOptions{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty update: %v", err)
	}

	stopped, err := c.StopEndpoint(ctx, "ep-1")
	if err != nil || stopped.State != EndpointStateStopped {
		t.Fatalf("stop %+v %v", stopped, err)
	}
	check("POST", "/v1/endpoints/ep-1/stop", "")
	if _, err := c.StartEndpoint(ctx, "ep-1"); err != nil {
		t.Fatal(err)
	}
	check("POST", "/v1/endpoints/ep-1/start", "")

	answer, err := c.TryEndpoint(ctx, "ep-1", []TryMessage{{Role: "user", Content: "hi"}})
	if err != nil || answer != "hello" {
		t.Fatalf("try %q %v", answer, err)
	}
	if got := check("POST", "/v1/endpoints/ep-1/try", ""); got.body["stream"] != nil {
		t.Fatalf("non-streamed try sent stream: %v", got.body)
	}
	if _, err := c.TryEndpoint(ctx, "ep-1", nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty try: %v", err)
	}

	reps, err := c.ListEndpointReplicas(ctx, "ep-1")
	if err != nil || len(reps) != 1 || reps[0].SandboxID != "sb-1" || reps[0].ReadyAt == nil {
		t.Fatalf("replicas %+v %v", reps, err)
	}
	logs, err := c.EndpointReplicaLogs(ctx, "ep-1", "r1")
	if err != nil || logs != "line" {
		t.Fatalf("logs %q %v", logs, err)
	}
	check("GET", "/v1/endpoints/ep-1/replicas/r1/logs", "")
	metrics, err := c.EndpointReplicaMetrics(ctx, "ep-1", "r1")
	if err != nil || metrics.GeneratedTokens != 42 || metrics.FirstTokenMeanMS != 12.5 {
		t.Fatalf("metrics %+v %v", metrics, err)
	}
	check("GET", "/v1/endpoints/ep-1/replicas/r1/metrics", "")

	keys, err := c.ListEndpointKeys(ctx, "ep-1")
	if err != nil || len(keys) != 1 || keys[0].Secret != "" {
		t.Fatalf("keys %+v %v", keys, err)
	}
	created, err := c.CreateEndpointKey(ctx, "ep-1", "ci")
	if err != nil || created.Secret != "bep_two" {
		t.Fatalf("create key %+v %v", created, err)
	}
	if got := check("POST", "/v1/endpoints/ep-1/keys", ""); got.body["name"] != "ci" {
		t.Fatalf("key body %v", got.body)
	}
	if err := c.RevokeEndpointKey(ctx, "ep-1", "key-1"); err != nil {
		t.Fatal(err)
	}
	check("DELETE", "/v1/endpoints/ep-1/keys/key-1", "")
	if err := c.DeleteEndpoint(ctx, "ep-1"); err != nil {
		t.Fatal(err)
	}
	check("DELETE", "/v1/endpoints/ep-1", "")

	n := f.count()
	if _, err := c.GetEndpoint(ctx, ""); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty id: %v", err)
	}
	if _, err := c.CreateEndpointKey(ctx, "ep-1", ""); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty key name: %v", err)
	}
	if f.count() != n {
		t.Fatal("an invalid call reached the service")
	}
}

func TestTryEndpointStream(t *testing.T) {
	stream := func(events ...string) fakeAnswer {
		return fakeAnswer{contentType: "text/event-stream", body: "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"}
	}
	collect := func(c *Client) (string, error) {
		var text strings.Builder
		for delta, err := range c.TryEndpointStream(context.Background(), "ep-1", []TryMessage{{Role: "user", Content: "hi"}}) {
			if err != nil {
				return text.String(), err
			}
			text.WriteString(delta)
		}
		return text.String(), nil
	}

	f, c := newFake(t, map[string]fakeAnswer{"POST /v1/endpoints/ep-1/try": stream(`{"delta":"hel"}`, `{"delta":"lo"}`, `{"done":true}`)})
	text, err := collect(c)
	if err != nil || text != "hello" {
		t.Fatalf("stream %q %v", text, err)
	}
	if got := f.last(t); got.body["stream"] != true {
		t.Fatalf("streamed try body %v", got.body)
	}

	_, c = newFake(t, map[string]fakeAnswer{"POST /v1/endpoints/ep-1/try": stream(`{"delta":"hel"}`, `{"error":"model crashed"}`)})
	text, err = collect(c)
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "model crashed") || text != "hel" {
		t.Fatalf("error event: %q %v", text, err)
	}

	_, c = newFake(t, map[string]fakeAnswer{"POST /v1/endpoints/ep-1/try": stream(`{"delta":"hel"}`)})
	if _, err = collect(c); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "ended before") {
		t.Fatalf("cut-off stream: %v", err)
	}

	_, c = newFake(t, map[string]fakeAnswer{"POST /v1/endpoints/ep-1/try": problemAnswer(409, "lifecycle_conflict", "The model is not ready yet.")})
	if _, err = collect(c); !errors.Is(err, ErrConflict) {
		t.Fatalf("refused stream: %v", err)
	}

	// Breaking out early does not leak or panic.
	_, c = newFake(t, map[string]fakeAnswer{"POST /v1/endpoints/ep-1/try": stream(`{"delta":"a"}`, `{"delta":"b"}`, `{"done":true}`)})
	for range c.TryEndpointStream(context.Background(), "ep-1", []TryMessage{{Role: "user", Content: "hi"}}) {
		break
	}
}

func TestEndpointErrors(t *testing.T) {
	cases := []struct {
		answer fakeAnswer
		kind   error
		code   string
		text   string
	}{
		{problemAnswer(404, "not_found", "no such endpoint"), ErrNotFound, "not_found", "no such endpoint"},
		{fakeAnswer{status: 404, contentType: "text/plain", body: "404 page not found"}, ErrNotFound, "", "not enabled"},
		{problemAnswer(400, "validation_failed", "access must be key or public"), ErrInvalidRequest, "validation_failed", "access must be"},
		{problemAnswer(403, "gpu_limit_exceeded", "over the limit"), ErrLimitReached, "gpu_limit_exceeded", ""},
		{problemAnswer(409, "quota_exceeded", "an organization may have 20 endpoints"), ErrLimitReached, "quota_exceeded", ""},
		{problemAnswer(503, "gpu_capacity_unavailable", "no a10"), ErrNoCapacity, "gpu_capacity_unavailable", ""},
	}
	for _, tc := range cases {
		_, c := newFake(t, map[string]fakeAnswer{"GET /v1/endpoints": tc.answer})
		_, err := c.ListEndpoints(context.Background())
		var e *Error
		if !errors.As(err, &e) || !errors.Is(err, tc.kind) || e.Code != tc.code || !strings.Contains(e.Message, tc.text) {
			t.Errorf("%d %s: err = %#v", tc.answer.status, tc.code, err)
		}
	}
}

func TestEndpointSecretsStayOutOfErrors(t *testing.T) {
	_, c := newFake(t, map[string]fakeAnswer{"POST /v1/endpoints/ep-1/keys": problemAnswer(409, "quota_exceeded", "an endpoint may have 20 keys")})
	_, err := c.CreateEndpointKey(context.Background(), "ep-1", "ci")
	if err == nil || strings.Contains(err.Error(), "byk_test") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateEndpointRepeatIssuesNewKey(t *testing.T) {
	// A repeated create (same Idempotency-Key) is answered without the first key.
	f, c := newFake(t, map[string]fakeAnswer{
		"POST /v1/endpoints":           {status: 201, body: endpointJSON},
		"POST /v1/endpoints/ep-1/keys": {status: 201, body: `{"id":"key-9","name":"default","hint":"zz","created_at":"2026-12-01T10:00:00Z","secret":"bep_new"}`},
	})
	ep, key, err := c.CreateEndpoint(context.Background(), CreateEndpointOptions{Name: "chat", ModelID: "qwen", IdempotencyKey: "same"})
	if err != nil || ep.ID != "ep-1" || key == nil || key.Secret != "bep_new" {
		t.Fatalf("ep %+v key %+v err %v", ep, key, err)
	}
	if got := f.last(t); got.path != "/v1/endpoints/ep-1/keys" || got.body["name"] != "default" {
		t.Fatalf("last request %+v", got)
	}
}

func TestCreateEndpointSendsAcceptLicense(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{"POST /v1/endpoints": {status: 201, body: endpointWithKey}})
	if _, _, err := c.CreateEndpoint(context.Background(), CreateEndpointOptions{Name: "chat", Repo: "acme/model", AcceptLicense: true}); err != nil {
		t.Fatal(err)
	}
	if got := f.last(t).body["accept_license"]; got != true {
		t.Fatalf("accept_license = %v, want true", got)
	}
}

func TestCreateEndpointLeavesAcceptLicenseOutByDefault(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{"POST /v1/endpoints": {status: 201, body: endpointWithKey}})
	if _, _, err := c.CreateEndpoint(context.Background(), CreateEndpointOptions{Name: "chat", Repo: "acme/model"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.last(t).body["accept_license"]; ok {
		t.Fatal("accept_license sent when not set")
	}
}

func TestCheckEndpointModelReportsLicenseConfirmation(t *testing.T) {
	_, c := newFake(t, map[string]fakeAnswer{
		"POST /v1/endpoint-models/check": {body: `{"repo":"acme/model","license":"llama3","license_confirm_required":true,"setup":"a10x1","setups":[],"notes":[]}`},
	})
	fit, err := c.CheckEndpointModel(context.Background(), "acme/model", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !fit.LicenseConfirmRequired || fit.License != "llama3" {
		t.Fatalf("fit = %+v", fit)
	}
}

var endpointWithKey = strings.TrimSuffix(endpointJSON, "}") + `,"key":{"id":"key-1","name":"default","hint":"a1b2","created_at":"2026-12-01T10:00:00Z","secret":"bep_secret"}}`

func TestWaitForEndpoint(t *testing.T) {
	old := endpointPollEvery
	endpointPollEvery = time.Millisecond
	t.Cleanup(func() { endpointPollEvery = old })

	starting := strings.Replace(endpointJSON, `"ready_replicas":1`, `"ready_replicas":0`, 1)
	if starting == endpointJSON {
		t.Fatal("fixture has no ready_replicas to change")
	}
	var calls int
	mu := sync.Mutex{}
	answer := func(body string, readyAfter int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if n >= readyAfter {
				_, _ = w.Write([]byte(endpointJSON))
				return
			}
			_, _ = w.Write([]byte(body))
		}
	}
	serve := func(h http.HandlerFunc) *Client {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		c, err := NewClient(WithAPIKey("byk_test"), WithEndpoint(srv.URL), WithMaxRetries(0))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	e, err := serve(answer(starting, 3)).WaitForEndpoint(context.Background(), "ep-1")
	if err != nil || e.ReadyReplicas == 0 || calls != 3 {
		t.Fatalf("ready: %v %v calls=%d", e, err, calls)
	}

	failing := strings.NewReplacer(`"status":"ready"`, `"status":"failing"`, `"oom once"`, `"out of memory"`).Replace(starting)
	_, err = serve(answer(failing, 1000)).WaitForEndpoint(context.Background(), "ep-1")
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("failing: %v", err)
	}

	stopped := strings.Replace(starting, `"state":"active"`, `"state":"stopped"`, 1)
	_, err = serve(answer(stopped, 1000)).WaitForEndpoint(context.Background(), "ep-1")
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("stopped: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = serve(answer(starting, 1000)).WaitForEndpoint(ctx, "ep-1")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled: %v", err)
	}
}
