package bonya

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
)

// Calling a model on an endpoint:
//
//	ai, err := client.Inference(ctx, "my-endpoint", "") // key from BONYA_ENDPOINT_KEY
//	answer, err := ai.Ask(ctx, "Write a haiku about GPUs")
//
//	for text, err := range ai.AskStream(ctx, "Tell me a story") {
//		if err != nil { return err }
//		fmt.Print(text)
//	}
//
// An application that holds only the endpoint's URL and a key needs no Bonya
// API key:
//
//	ai, err := bonya.NewInference("https://my-endpoint-abc123.run.bonya.ai/v1", "bep_...")
//
// Any OpenAI-compatible client works too: see Endpoint.OpenAI.

// EndpointKeyEnv is the environment variable read for an endpoint key when
// none is given.
const EndpointKeyEnv = "BONYA_ENDPOINT_KEY"

// OpenAIConfig is what an OpenAI-compatible client needs to call an
// endpoint: BaseURL as its base URL, Model as the model, and an endpoint key
// (EndpointKey.Secret) as its API key. A public endpoint accepts any key.
type OpenAIConfig struct {
	BaseURL string
	Model   string
}

// OpenAI returns the settings for calling the endpoint with an
// OpenAI-compatible client.
func (e *Endpoint) OpenAI() OpenAIConfig {
	return OpenAIConfig{BaseURL: e.URL, Model: e.Name}
}

// Inference calls an endpoint's model over the endpoint's own URL, the way an
// application does. It is safe for concurrent use.
type Inference struct {
	baseURL    *url.URL
	key        string
	http       *http.Client
	maxRetries int

	mu    sync.Mutex
	model string
}

// InferenceOption configures NewInference.
type InferenceOption func(*Inference)

// WithInferenceModel sets the model name (the endpoint's name). Without it
// the client asks the endpoint once, on first use.
func WithInferenceModel(model string) InferenceOption {
	return func(i *Inference) {
		i.model = model
	}
}

// WithInferenceHTTPClient sets the HTTP client. It should have no Timeout,
// which would cut long answers short: bound calls with their context.
func WithInferenceHTTPClient(hc *http.Client) InferenceOption {
	return func(i *Inference) { i.http = hc }
}

// WithInferenceMaxRetries sets how often a request that never reached the
// model (for example while no replica is ready yet) is retried. Default 2.
func WithInferenceMaxRetries(n int) InferenceOption {
	return func(i *Inference) {
		if n >= 0 {
			i.maxRetries = n
		}
	}
}

// NewInference returns a client for the endpoint at url (Endpoint.URL). key
// is an endpoint key secret; empty reads BONYA_ENDPOINT_KEY, and a public
// endpoint needs none.
func NewInference(endpointURL, key string, opts ...InferenceOption) (*Inference, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(endpointURL), "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname()))) {
		return nil, invalidArgument("endpoint URL must be an https URL, like https://name-abc123.run.bonya.ai/v1")
	}
	if !strings.HasSuffix(u.Path, "/v1") {
		u.Path = strings.TrimRight(u.Path, "/") + "/v1"
	}
	if key == "" {
		key = strings.TrimSpace(os.Getenv(EndpointKeyEnv))
	}
	i := &Inference{baseURL: u, key: key, maxRetries: defaultMaxRetries}
	for _, opt := range opts {
		opt(i)
	}
	if i.http == nil {
		if i.http, err = newHTTPClient(os.Getenv("BONYA_CA_BUNDLE")); err != nil {
			return nil, err
		}
	}
	return i, nil
}

// Inference returns an inference client for an endpoint, named by id or
// name. key is an endpoint key secret (not the Bonya API key); empty reads
// BONYA_ENDPOINT_KEY, and a public endpoint needs none.
func (c *Client) Inference(ctx context.Context, idOrName, key string) (*Inference, error) {
	e, err := c.FindEndpoint(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	return NewInference(e.URL, key, WithInferenceModel(e.Name),
		WithInferenceHTTPClient(c.http), WithInferenceMaxRetries(c.maxRetries))
}

// FindEndpoint returns the endpoint with this id or name.
func (c *Client) FindEndpoint(ctx context.Context, idOrName string) (*Endpoint, error) {
	if idOrName == "" {
		return nil, invalidArgument("endpoint id or name is required")
	}
	list, err := c.ListEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == idOrName {
			return &list[i], nil
		}
	}
	for i := range list {
		if list[i].Name == idOrName {
			return &list[i], nil
		}
	}
	return nil, &Error{Kind: ErrNotFound, Message: "no endpoint has the id or name " + idOrName}
}

// Model returns the model name the endpoint serves (its name).
// A failed lookup is tried again on the next call.
func (i *Inference) Model(ctx context.Context) (string, error) {
	i.mu.Lock()
	model := i.model
	i.mu.Unlock()
	if model != "" {
		return model, nil
	}
	resp, err := i.Do(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Data) == 0 || out.Data[0].ID == "" {
		return "", &Error{Kind: ErrInternal, Message: "the endpoint did not name its model"}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.model == "" {
		i.model = out.Data[0].ID
	}
	return i.model, nil
}

// Ask sends one prompt and returns the answer.
func (i *Inference) Ask(ctx context.Context, prompt string) (string, error) {
	resp, err := i.Chat(ctx, ChatRequest{Messages: []ChatMessage{{Role: "user", Content: prompt}}})
	if err != nil {
		return "", err
	}
	return resp.Text(), nil
}

// AskStream sends one prompt and yields the answer's text as it arrives.
func (i *Inference) AskStream(ctx context.Context, prompt string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for chunk, err := range i.ChatStream(ctx, ChatRequest{Messages: []ChatMessage{{Role: "user", Content: prompt}}}) {
			if err != nil {
				yield("", err)
				return
			}
			if text := chunk.Text(); text != "" && !yield(text, nil) {
				return
			}
		}
	}
}

// Embed returns one vector per text, from an embedding endpoint.
func (i *Inference) Embed(ctx context.Context, texts ...string) ([][]float64, error) {
	if len(texts) == 0 {
		return nil, invalidArgument("at least one text is required")
	}
	model, err := i.Model(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := i.doJSON(ctx, "/embeddings", map[string]any{"model": model, "input": texts}, &out); err != nil {
		return nil, err
	}
	if len(out.Data) != len(texts) {
		return nil, &Error{Kind: ErrInternal, Message: fmt.Sprintf("asked for %d embeddings, got %d", len(texts), len(out.Data))}
	}
	vectors := make([][]float64, len(texts))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(vectors) || vectors[d.Index] != nil {
			// No usable indexes: the answer is in input order.
			for n, d := range out.Data {
				vectors[n] = d.Embedding
			}
			break
		}
		vectors[d.Index] = d.Embedding
	}
	return vectors, nil
}

// ChatMessage is one message of a chat: Role is "system", "user",
// "assistant" or "tool". Content is a string, or for vision models a list of
// content parts, as in the OpenAI API.
type ChatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content,omitempty"`
	// ToolCalls and ToolCallID carry tool use, in the OpenAI shape.
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// Text returns Content when it is a string.
func (m ChatMessage) Text() string {
	s, _ := m.Content.(string)
	return s
}

// ChatRequest is a chat completion request, for more than Ask offers. Zero
// fields are left out. Extra adds any other OpenAI request field (tools,
// response_format, ...) as given.
type ChatRequest struct {
	Messages    []ChatMessage
	MaxTokens   int
	Temperature *float64
	Extra       map[string]any
}

// Usage counts a request's tokens.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatResponse is a chat completion.
type ChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int         `json:"index"`
		Message      ChatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

// Text returns the first choice's text.
func (r *ChatResponse) Text() string {
	if len(r.Choices) == 0 {
		return ""
	}
	return r.Choices[0].Message.Text()
}

// ChatChunk is one piece of a streamed chat completion.
type ChatChunk struct {
	ID      string `json:"id"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role      string          `json:"role,omitempty"`
			Content   string          `json:"content,omitempty"`
			ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

// Text returns the first choice's new text.
func (c *ChatChunk) Text() string {
	if len(c.Choices) == 0 {
		return ""
	}
	return c.Choices[0].Delta.Content
}

func (i *Inference) chatBody(ctx context.Context, req ChatRequest, stream bool) (map[string]any, error) {
	if len(req.Messages) == 0 {
		return nil, invalidArgument("at least one message is required")
	}
	body := map[string]any{}
	maps.Copy(body, req.Extra)
	if _, ok := body["model"]; !ok {
		model, err := i.Model(ctx)
		if err != nil {
			return nil, err
		}
		body["model"] = model
	}
	body["messages"] = req.Messages
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	delete(body, "stream")
	if stream {
		body["stream"] = true
	}
	return body, nil
}

// Chat sends a chat completion and returns the whole answer.
func (i *Inference) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	body, err := i.chatBody(ctx, req, false)
	if err != nil {
		return nil, err
	}
	var out ChatResponse
	if err := i.doJSON(ctx, "/chat/completions", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ChatStream sends a chat completion and yields its chunks as they arrive.
// It stops after the first error, which it yields once; an answer cut off
// before its end is an ErrUnavailable error.
func (i *Inference) ChatStream(ctx context.Context, req ChatRequest) iter.Seq2[*ChatChunk, error] {
	return func(yield func(*ChatChunk, error) bool) {
		body, err := i.chatBody(ctx, req, true)
		if err != nil {
			yield(nil, err)
			return
		}
		resp, err := i.Do(ctx, http.MethodPost, "/chat/completions", body)
		if err != nil {
			yield(nil, err)
			return
		}
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for scanner.Scan() {
			data, ok := strings.CutPrefix(scanner.Text(), "data:")
			if !ok {
				continue
			}
			data = strings.TrimSpace(data)
			if data == "[DONE]" {
				return
			}
			var probe struct {
				Error *inferenceProblem `json:"error"`
			}
			if json.Unmarshal([]byte(data), &probe) == nil && probe.Error != nil {
				yield(nil, probe.Error.toError(http.StatusInternalServerError, ""))
				return
			}
			var chunk ChatChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				yield(nil, &Error{Kind: ErrInternal, Message: "decode chunk: " + err.Error(), cause: err})
				return
			}
			if !yield(&chunk, nil) {
				return
			}
		}
		msg := "the answer stream ended before it was done"
		if err := scanner.Err(); err != nil {
			msg += ": " + err.Error()
		}
		yield(nil, &Error{Kind: ErrUnavailable, Message: msg, cause: scanner.Err()})
	}
}

func (i *Inference) doJSON(ctx context.Context, path string, body, out any) error {
	resp, err := i.Do(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return &Error{Kind: ErrInternal, Message: "decode response: " + err.Error(), cause: err}
	}
	return nil
}

// Do sends any request of the model API: path is relative to the base URL
// (for example "/completions"), and body, when not nil, is sent as JSON. It
// returns a 2xx response whose body the caller must close; any other answer
// is an *Error. A request is retried only when it never reached the model.
// path may carry a query, like "/files?purpose=batch".
func (i *Inference) Do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return nil, invalidArgument("encode request: " + err.Error())
		}
	}
	rel, err := url.Parse(strings.TrimLeft(path, "/"))
	if err != nil || rel.IsAbs() || rel.Host != "" {
		return nil, invalidArgument("path must be relative to the endpoint URL, like /chat/completions")
	}
	target := *i.baseURL
	target.Path = target.Path + "/" + rel.Path
	target.RawQuery = rel.RawQuery
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(raw))
		if err != nil {
			return nil, invalidArgument("build request: " + err.Error())
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("User-Agent", userAgent)
		if i.key != "" {
			req.Header.Set("Authorization", "Bearer "+i.key)
		}
		resp, err := i.http.Do(req)
		var sdkErr *Error
		switch {
		case err != nil:
			sdkErr = transportError(ctx, &request{method: method}, err)
			var opErr *net.OpError
			if !errors.As(err, &opErr) || opErr.Op != "dial" || ctx.Err() != nil {
				return nil, sdkErr // it may have reached the model
			}
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return resp, nil
		default:
			sdkErr = inferenceError(resp)
			resp.Body.Close()
			if !notForwarded[sdkErr.Code] {
				return nil, sdkErr
			}
		}
		if attempt >= i.maxRetries || !sleepBeforeRetry(ctx, sdkErr.RetryAfter, attempt) {
			return nil, sdkErr
		}
	}
}

// inferenceProblem is the endpoint's (and the model server's) error body.
type inferenceProblem struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

func (p *inferenceProblem) toError(status int, retryAfter string) *Error {
	e := &Error{Message: p.Message, RetryAfter: parseRetryAfter(retryAfter)}
	var code string
	if json.Unmarshal(p.Code, &code) == nil {
		e.Code = code
	}
	if kind, ok := inferenceCodeKinds[e.Code]; ok {
		e.Kind = kind
	} else {
		e.Kind = kindForStatus(status)
	}
	if e.Message == "" {
		e.Message = strings.ToLower(http.StatusText(status))
	}
	return e
}

func inferenceError(resp *http.Response) *Error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var body struct {
		Error *inferenceProblem `json:"error"`
		// Some model server errors are flat: {"message", "type", "code"}.
		inferenceProblem
	}
	if mediaType == "application/json" && json.Unmarshal(raw, &body) == nil {
		if body.Error != nil {
			return body.Error.toError(resp.StatusCode, resp.Header.Get("Retry-After"))
		}
		if body.Message != "" {
			return body.inferenceProblem.toError(resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	return (&inferenceProblem{}).toError(resp.StatusCode, resp.Header.Get("Retry-After"))
}

// Conversation is a chat that keeps its context: each Ask sends the whole
// conversation so far, so the model remembers earlier turns.
//
//	chat := ai.Conversation("You are a helpful support agent. Product docs: ...")
//	answer, err := chat.Ask(ctx, "How do I reset my password?")
//	answer, err = chat.Ask(ctx, "And if I lost my email too?") // remembers the first question
//
// The whole conversation must fit the endpoint's context length
// (Endpoint.MaxContext tokens); call Reset to start over. A Conversation is
// not safe for concurrent use.
type Conversation struct {
	ai       *Inference
	messages []ChatMessage
}

// Conversation starts a chat. system, when not empty, is the instructions
// and background context the model gets before every turn.
func (i *Inference) Conversation(system string) *Conversation {
	c := &Conversation{ai: i}
	if system != "" {
		c.messages = []ChatMessage{{Role: "system", Content: system}}
	}
	return c
}

// Ask sends a message with the conversation so far and returns the answer,
// which joins the conversation.
func (c *Conversation) Ask(ctx context.Context, message string) (string, error) {
	resp, err := c.ai.Chat(ctx, ChatRequest{Messages: c.with(message)})
	if err != nil {
		return "", err
	}
	reply := ChatMessage{Role: "assistant", Content: ""}
	if len(resp.Choices) > 0 {
		reply = resp.Choices[0].Message // keeps tool calls, if any
	}
	c.messages = append(c.messages, ChatMessage{Role: "user", Content: message}, reply)
	return reply.Text(), nil
}

// AskStream is Ask with the answer's text yielded as it arrives. The turn
// joins the conversation only when the answer is complete, as text: for tool
// use, call Ask.
func (c *Conversation) AskStream(ctx context.Context, message string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		var answer strings.Builder
		for chunk, err := range c.ai.ChatStream(ctx, ChatRequest{Messages: c.with(message)}) {
			if err != nil {
				yield("", err)
				return
			}
			text := chunk.Text()
			answer.WriteString(text)
			if text != "" && !yield(text, nil) {
				return
			}
		}
		c.messages = append(c.messages, ChatMessage{Role: "user", Content: message}, ChatMessage{Role: "assistant", Content: answer.String()})
	}
}

// Add puts messages into the conversation without asking, for example an
// earlier history or extra context as a "user" or "system" message.
func (c *Conversation) Add(messages ...ChatMessage) { c.messages = append(c.messages, messages...) }

// Messages returns the conversation so far.
func (c *Conversation) Messages() []ChatMessage { return slices.Clone(c.messages) }

// Reset forgets every turn and keeps the system instructions.
func (c *Conversation) Reset() {
	if len(c.messages) > 0 && c.messages[0].Role == "system" {
		c.messages = c.messages[:1]
		return
	}
	c.messages = nil
}

func (c *Conversation) with(message string) []ChatMessage {
	return append(slices.Clone(c.messages), ChatMessage{Role: "user", Content: message})
}
