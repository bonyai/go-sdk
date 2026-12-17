package bonya

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// An inference endpoint serves a model at its own HTTPS URL with an
// OpenAI-compatible API (for example URL + "/chat/completions"). Its
// replicas run on GPUs. The endpoint routes exist only on services where
// endpoints are enabled; elsewhere every call fails with ErrNotFound.

// EndpointAccess is who may call an endpoint's URL.
type EndpointAccess string

const (
	// EndpointAccessKey: callers send "Authorization: Bearer <key secret>"
	// with one of the endpoint's keys. The default.
	EndpointAccessKey EndpointAccess = "key"
	// EndpointAccessPublic: anyone with the URL may call it.
	EndpointAccessPublic EndpointAccess = "public"
)

// Endpoint states, as set by StopEndpoint and StartEndpoint. Status says
// what the replicas are doing.
const (
	EndpointStateActive  = "active"
	EndpointStateStopped = "stopped"
)

// Endpoint is an inference endpoint.
type Endpoint struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// URL is the base of the endpoint's OpenAI-compatible API, ending in /v1.
	URL string `json:"url"`
	// State is EndpointStateActive or EndpointStateStopped.
	State string `json:"state"`
	// Status is starting, ready, scaling, degraded, failing, stopping or
	// stopped.
	Status string         `json:"status"`
	Access EndpointAccess `json:"access"`
	// Kind is chat, vision or embedding.
	Kind       string `json:"kind"`
	ModelID    string `json:"model_id,omitempty"`
	Repo       string `json:"repo"`
	Revision   string `json:"revision"`
	License    string `json:"license"`
	MaxContext int    `json:"max_context"`
	// GPUType and GPUCount are one replica's GPUs.
	GPUType       string `json:"gpu_type,omitempty"`
	GPUCount      int    `json:"gpu_count"`
	Replicas      int    `json:"replicas"`
	ReadyReplicas int    `json:"ready_replicas"`
	LastError     string `json:"last_error,omitempty"`
	HFSecretID    string `json:"hf_secret_id,omitempty"`
	// LicenseAcceptedAt is when the license was confirmed with
	// CreateEndpointOptions.AcceptLicense; nil if it needed no confirmation.
	LicenseAcceptedAt *time.Time `json:"license_accepted_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// EndpointModel is a model from the endpoint model library.
type EndpointModel struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Kind         string `json:"kind"`
	Repo         string `json:"repo"`
	Revision     string `json:"revision"`
	License      string `json:"license"`
	WeightsBytes int64  `json:"weights_bytes"`
	MaxContext   int    `json:"max_context"`
	GPUType      string `json:"gpu_type,omitempty"`
	GPUCount     int    `json:"gpu_count"`
}

// FoundModel is a Hugging Face repository found by SearchEndpointModels.
type FoundModel struct {
	Repo      string `json:"repo"`
	Downloads int64  `json:"downloads"`
	Gated     bool   `json:"gated"`
	// Licensed: its license is one that endpoints serve.
	Licensed bool `json:"licensed"`
}

// EndpointSetup is one replica size a model was checked against.
type EndpointSetup struct {
	// ID is what to pass as CreateEndpointOptions.Setup, like "a10x2".
	ID       string `json:"id"`
	Name     string `json:"name"`
	GPUType  string `json:"gpu_type"`
	GPUCount int    `json:"gpu_count"`
	MemoryGB int64  `json:"memory_gb"`
	VCPUs    int32  `json:"vcpus"`
	RAMGB    int64  `json:"ram_gb"`
	// Fits: the model fits in this setup's GPU memory.
	Fits bool `json:"fits"`
	// Available: it can be started now. If not, and it fits, Reason says why.
	Available bool `json:"available"`
	// Plan: the organization's plan does not include it.
	Plan       bool   `json:"plan"`
	MaxContext int    `json:"max_context,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ModelFit is what CheckEndpointModel found about a model.
type ModelFit struct {
	// ModelID is set when the repository is a library model.
	ModelID  string `json:"model_id,omitempty"`
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
	Kind     string `json:"kind"`
	License  string `json:"license"`
	// LicenseConfirmRequired is true when the license is not on the
	// permissive list: creating an endpoint from this model then needs
	// CreateEndpointOptions.AcceptLicense, confirming you may deploy it.
	LicenseConfirmRequired bool   `json:"license_confirm_required,omitempty"`
	WeightsBytes           int64  `json:"weights_bytes"`
	MaxContext             int    `json:"max_context"`
	Architecture           string `json:"architecture"`
	// Setup is the smallest setup that holds the model; empty if none does.
	Setup  string          `json:"setup"`
	Setups []EndpointSetup `json:"setups"`
	Notes  []string        `json:"notes"`
}

// EndpointReplica is one running copy of an endpoint's model.
type EndpointReplica struct {
	ID        string     `json:"id"`
	State     string     `json:"state"`
	SandboxID string     `json:"sandbox_id,omitempty"`
	Step      string     `json:"step"`
	CreatedAt time.Time  `json:"created_at"`
	ReadyAt   *time.Time `json:"ready_at,omitempty"`
}

// ReplicaMetrics are a replica's model server counters since it started.
type ReplicaMetrics struct {
	Running          float64 `json:"running"`
	Waiting          float64 `json:"waiting"`
	CacheUsage       float64 `json:"cache_usage"`
	PromptTokens     float64 `json:"prompt_tokens"`
	GeneratedTokens  float64 `json:"generated_tokens"`
	Requests         float64 `json:"requests"`
	FirstTokenMeanMS float64 `json:"first_token_mean_ms"`
	RequestMeanMS    float64 `json:"request_mean_ms"`
}

// EndpointKey is a key for calling an endpoint whose access is
// EndpointAccessKey.
type EndpointKey struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Hint is the end of the secret, to tell keys apart.
	Hint      string    `json:"hint"`
	CreatedAt time.Time `json:"created_at"`
	// Secret is set only on the key as it was created; it cannot be read
	// again. Send it as "Authorization: Bearer <Secret>".
	Secret string `json:"secret,omitempty"`
}

// TryMessage is one chat message for TryEndpoint. Messages alternate
// between "user" and "assistant", starting and ending with "user".
type TryMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// CreateEndpointOptions configures Client.CreateEndpoint. Set ModelID for a
// library model, or Repo for a Hugging Face repository.
type CreateEndpointOptions struct {
	// Name becomes part of the URL.
	Name    string
	ModelID string
	Repo    string
	// Revision pins the repository's revision; empty is the default branch.
	Revision string
	// HFSecretID is a secret holding a Hugging Face token, for gated models.
	HFSecretID string
	// Setup is one replica's GPUs, like "a10x2" (see CheckEndpointModel);
	// empty is the smallest that holds the model.
	Setup string
	// MaxContext replaces the context length the check worked out.
	MaxContext int
	// Replicas is 1 to 8; zero means 1.
	Replicas int
	// Access defaults to EndpointAccessKey, which also creates a first key.
	Access EndpointAccess
	// AcceptLicense confirms you have the right to deploy a model whose
	// license is not on the permissive list. CheckEndpointModel reports
	// those as LicenseConfirmRequired; without it, creating one fails with a
	// validation error that names the license.
	AcceptLicense bool
	// IdempotencyKey makes the create safe to repeat. Empty generates one
	// per call, which the SDK keeps across its own retries.
	IdempotencyKey string
}

// UpdateEndpointOptions configures Client.UpdateEndpoint. Nil fields keep
// their value; at least one must be set.
type UpdateEndpointOptions struct {
	Replicas *int
	Access   *EndpointAccess
}

const (
	endpointsPath      = "/v1/endpoints"
	endpointModelsPath = "/v1/endpoint-models"
	// endpointCallTimeout covers calls that wait for the model server or
	// Hugging Face (the service gives try 55 seconds).
	endpointCallTimeout = 2 * time.Minute
)

func endpointPath(id string, parts ...string) (string, error) {
	path, err := idPath(endpointsPath, id, "endpoint")
	if err != nil {
		return "", err
	}
	for _, part := range parts {
		path += "/" + url.PathEscape(part)
	}
	return path, nil
}

// endpointJSON is doJSON for the endpoint routes. A 404 without a problem
// code comes from a service that has no endpoint routes at all.
func (c *Client) endpointJSON(ctx context.Context, req *request, out any) error {
	return endpointsError(c.doJSON(ctx, req, out))
}

func endpointsError(err error) error {
	var e *Error
	if errors.As(err, &e) && e.Kind == ErrNotFound && e.Code == "" {
		e.Message = "inference endpoints are not enabled on this service"
	}
	return err
}

// ListEndpointModels lists the model library: models that are tested to run
// on endpoints.
func (c *Client) ListEndpointModels(ctx context.Context) ([]EndpointModel, error) {
	var out struct {
		Models []EndpointModel `json:"models"`
	}
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: endpointModelsPath}, &out); err != nil {
		return nil, err
	}
	return out.Models, nil
}

// SearchEndpointModels searches public Hugging Face models, most downloaded
// first.
func (c *Client) SearchEndpointModels(ctx context.Context, query string) ([]FoundModel, error) {
	if strings.TrimSpace(query) == "" {
		return nil, invalidArgument("search query is required")
	}
	ctx, cancel := withCallTimeout(ctx, endpointCallTimeout)
	defer cancel()
	var out struct {
		Models []FoundModel `json:"models"`
	}
	if err := c.endpointJSON(ctx, &request{
		method: http.MethodGet, path: endpointModelsPath + "/search", query: url.Values{"q": {query}},
	}, &out); err != nil {
		return nil, err
	}
	return out.Models, nil
}

// CheckEndpointModel works out whether a Hugging Face repository can be
// served and on which setups. hfSecretID is needed for gated models only.
func (c *Client) CheckEndpointModel(ctx context.Context, repo, revision, hfSecretID string) (*ModelFit, error) {
	if repo == "" {
		return nil, invalidArgument("repository is required")
	}
	ctx, cancel := withCallTimeout(ctx, endpointCallTimeout)
	defer cancel()
	body := struct {
		Repo       string `json:"repo"`
		Revision   string `json:"revision,omitempty"`
		HFSecretID string `json:"hf_secret_id,omitempty"`
	}{repo, revision, hfSecretID}
	var out ModelFit
	if err := c.endpointJSON(ctx, &request{
		method: http.MethodPost, path: endpointModelsPath + "/check", json: body, idempotent: true,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListEndpoints lists the organization's endpoints, newest first.
func (c *Client) ListEndpoints(ctx context.Context) ([]Endpoint, error) {
	var out struct {
		Endpoints []Endpoint `json:"endpoints"`
	}
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: endpointsPath}, &out); err != nil {
		return nil, err
	}
	return out.Endpoints, nil
}

// CreateEndpoint creates an endpoint and starts its replicas; it returns
// before they are ready (poll GetEndpoint until ReadyReplicas > 0). With key
// access it also returns a key whose Secret is shown only here. When the
// service answers a repeat of the create (same IdempotencyKey, for example
// after a dropped connection) it no longer has the first key's secret, so a
// new key is created; revoke unused keys with RevokeEndpointKey.
func (c *Client) CreateEndpoint(ctx context.Context, opts CreateEndpointOptions) (*Endpoint, *EndpointKey, error) {
	if opts.Name == "" {
		return nil, nil, invalidArgument("endpoint name is required")
	}
	if (opts.ModelID == "") == (opts.Repo == "") {
		return nil, nil, invalidArgument("set exactly one of ModelID and Repo")
	}
	if opts.Replicas < 0 {
		return nil, nil, invalidArgument("replicas must not be negative")
	}
	key := opts.IdempotencyKey
	if key == "" {
		key = newIdempotencyKey()
	}
	body := struct {
		Name          string         `json:"name"`
		ModelID       string         `json:"model_id,omitempty"`
		Repo          string         `json:"repo,omitempty"`
		Revision      string         `json:"revision,omitempty"`
		HFSecretID    string         `json:"hf_secret_id,omitempty"`
		Setup         string         `json:"setup,omitempty"`
		MaxContext    int            `json:"max_context,omitempty"`
		Replicas      int            `json:"replicas,omitempty"`
		Access        EndpointAccess `json:"access,omitempty"`
		AcceptLicense bool           `json:"accept_license,omitempty"`
	}{opts.Name, opts.ModelID, opts.Repo, opts.Revision, opts.HFSecretID, opts.Setup, opts.MaxContext, opts.Replicas, opts.Access, opts.AcceptLicense}
	ctx, cancel := withCallTimeout(ctx, endpointCallTimeout)
	defer cancel()
	var out struct {
		Endpoint
		Key *EndpointKey `json:"key,omitempty"`
	}
	if err := c.endpointJSON(ctx, &request{
		method: http.MethodPost, path: endpointsPath, json: body, idempotencyKey: key,
	}, &out); err != nil {
		return nil, nil, err
	}
	if out.Access == EndpointAccessKey && out.Key == nil {
		newKey, err := c.CreateEndpointKey(ctx, out.ID, "default")
		if err != nil {
			return &out.Endpoint, nil, err
		}
		out.Key = newKey
	}
	return &out.Endpoint, out.Key, nil
}

// Wait settings for WaitForEndpoint. Loading a model takes minutes, so it
// polls slowly. A variable so tests can shorten it.
var (
	endpointPollEvery   = 5 * time.Second
	endpointWaitTimeout = 30 * time.Minute
)

// WaitForEndpoint polls until a replica of the endpoint is ready and returns
// the endpoint as last seen. It fails with ErrConflict when the endpoint is
// failing (the error carries LastError) or stopped, and with ErrUnavailable
// when ctx ends or 30 minutes pass first.
func (c *Client) WaitForEndpoint(ctx context.Context, id string) (*Endpoint, error) {
	deadline := time.Now().Add(endpointWaitTimeout)
	for {
		e, err := c.GetEndpoint(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case e.ReadyReplicas > 0:
			return e, nil
		case e.State == EndpointStateStopped:
			return e, &Error{Kind: ErrConflict, Message: "the endpoint is stopped; StartEndpoint loads the model again"}
		case e.Status == "failing":
			msg := "the endpoint is failing"
			if e.LastError != "" {
				msg += ": " + e.LastError
			}
			return e, &Error{Kind: ErrConflict, Message: msg}
		case time.Now().After(deadline):
			return e, &Error{Kind: ErrUnavailable, Message: "the endpoint is not ready yet (" + e.Status + ")"}
		}
		if err := sleepCtx(ctx, endpointPollEvery); err != nil {
			return e, &Error{Kind: ErrUnavailable, Message: "stopped waiting for the endpoint", cause: err}
		}
	}
}

// GetEndpoint fetches an endpoint by id.
func (c *Client) GetEndpoint(ctx context.Context, id string) (*Endpoint, error) {
	path, err := endpointPath(id)
	if err != nil {
		return nil, err
	}
	var out Endpoint
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: path}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateEndpoint changes an endpoint's replica count or access. The model,
// GPUs and context length are fixed for the endpoint's life.
func (c *Client) UpdateEndpoint(ctx context.Context, id string, opts UpdateEndpointOptions) (*Endpoint, error) {
	path, err := endpointPath(id)
	if err != nil {
		return nil, err
	}
	if opts.Replicas == nil && opts.Access == nil {
		return nil, invalidArgument("set Replicas or Access")
	}
	body := struct {
		Replicas *int            `json:"replicas,omitempty"`
		Access   *EndpointAccess `json:"access,omitempty"`
	}{opts.Replicas, opts.Access}
	var out Endpoint
	if err := c.endpointJSON(ctx, &request{method: http.MethodPatch, path: path, json: body, idempotent: true}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteEndpoint deletes an endpoint, its replicas and its keys.
func (c *Client) DeleteEndpoint(ctx context.Context, id string) error {
	path, err := endpointPath(id)
	if err != nil {
		return err
	}
	return c.endpointJSON(ctx, &request{method: http.MethodDelete, path: path, idempotent: true}, nil)
}

// StopEndpoint stops an endpoint's replicas and frees their GPUs. Its name,
// URL and keys stay; calls to the URL fail until StartEndpoint.
func (c *Client) StopEndpoint(ctx context.Context, id string) (*Endpoint, error) {
	return c.setEndpointState(ctx, id, "stop")
}

// StartEndpoint starts a stopped endpoint's replicas again.
func (c *Client) StartEndpoint(ctx context.Context, id string) (*Endpoint, error) {
	return c.setEndpointState(ctx, id, "start")
}

func (c *Client) setEndpointState(ctx context.Context, id, action string) (*Endpoint, error) {
	path, err := endpointPath(id, action)
	if err != nil {
		return nil, err
	}
	var out Endpoint
	if err := c.endpointJSON(ctx, &request{method: http.MethodPost, path: path, idempotent: true}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func tryBody(messages []TryMessage, stream bool) (any, error) {
	if len(messages) == 0 {
		return nil, invalidArgument("at least one message is required")
	}
	return struct {
		Messages []TryMessage `json:"messages"`
		Stream   bool         `json:"stream,omitempty"`
	}{messages, stream}, nil
}

// TryEndpoint sends a short chat to a ready endpoint and returns the answer,
// as the console's try box does (answers are capped at 512 tokens). It is for
// checking an endpoint: to use the model, call Client.Inference.
func (c *Client) TryEndpoint(ctx context.Context, id string, messages []TryMessage) (string, error) {
	path, err := endpointPath(id, "try")
	if err != nil {
		return "", err
	}
	body, err := tryBody(messages, false)
	if err != nil {
		return "", err
	}
	ctx, cancel := withCallTimeout(ctx, endpointCallTimeout)
	defer cancel()
	var out struct {
		Answer string `json:"answer"`
	}
	if err := c.endpointJSON(ctx, &request{method: http.MethodPost, path: path, json: body}, &out); err != nil {
		return "", err
	}
	return out.Answer, nil
}

// TryEndpointStream is TryEndpoint with the answer streamed: it yields each
// piece of text as it arrives. It stops after the first error, which it
// yields once; an answer cut off before its end is an ErrUnavailable error.
//
//	for delta, err := range client.TryEndpointStream(ctx, id, messages) {
//		if err != nil { return err }
//		fmt.Print(delta)
//	}
func (c *Client) TryEndpointStream(ctx context.Context, id string, messages []TryMessage) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		path, err := endpointPath(id, "try")
		if err != nil {
			yield("", err)
			return
		}
		body, err := tryBody(messages, true)
		if err != nil {
			yield("", err)
			return
		}
		ctx, cancel := withCallTimeout(ctx, endpointCallTimeout)
		defer cancel()
		resp, err := c.do(ctx, &request{method: http.MethodPost, path: path, json: body, stream: true})
		if err != nil {
			yield("", endpointsError(err))
			return
		}
		defer resp.Body.Close()
		for delta, err := range tryEvents(resp) {
			if !yield(delta, err) || err != nil {
				return
			}
		}
	}
}

// tryEvents reads the server-sent events of a streamed try: {"delta"} for
// each piece of text, then {"done"} or {"error"}.
func tryEvents(resp *http.Response) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for scanner.Scan() {
			data, ok := strings.CutPrefix(scanner.Text(), "data:")
			if !ok {
				continue
			}
			var event struct {
				Delta *string `json:"delta"`
				Done  bool    `json:"done"`
				Error *string `json:"error"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &event); err != nil {
				yield("", &Error{Kind: ErrInternal, Message: "decode answer event: " + err.Error(), cause: err})
				return
			}
			switch {
			case event.Error != nil:
				yield("", &Error{Kind: ErrUnavailable, Message: "the endpoint could not answer: " + *event.Error})
				return
			case event.Done:
				return
			case event.Delta != nil:
				if !yield(*event.Delta, nil) {
					return
				}
			}
		}
		msg := "the answer stream ended before it was done"
		if err := scanner.Err(); err != nil {
			msg += ": " + err.Error()
		}
		yield("", &Error{Kind: ErrUnavailable, Message: msg, cause: scanner.Err()})
	}
}

// ListEndpointReplicas lists an endpoint's replicas.
func (c *Client) ListEndpointReplicas(ctx context.Context, id string) ([]EndpointReplica, error) {
	path, err := endpointPath(id, "replicas")
	if err != nil {
		return nil, err
	}
	var out struct {
		Replicas []EndpointReplica `json:"replicas"`
	}
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: path}, &out); err != nil {
		return nil, err
	}
	return out.Replicas, nil
}

// EndpointReplicaLogs returns the end of a replica's model server log.
func (c *Client) EndpointReplicaLogs(ctx context.Context, id, replicaID string) (string, error) {
	if replicaID == "" {
		return "", invalidArgument("replica id is required")
	}
	path, err := endpointPath(id, "replicas", replicaID, "logs")
	if err != nil {
		return "", err
	}
	var out struct {
		Log string `json:"log"`
	}
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: path}, &out); err != nil {
		return "", err
	}
	return out.Log, nil
}

// EndpointReplicaMetrics returns a replica's model server counters.
func (c *Client) EndpointReplicaMetrics(ctx context.Context, id, replicaID string) (*ReplicaMetrics, error) {
	if replicaID == "" {
		return nil, invalidArgument("replica id is required")
	}
	path, err := endpointPath(id, "replicas", replicaID, "metrics")
	if err != nil {
		return nil, err
	}
	var out ReplicaMetrics
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: path}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListEndpointKeys lists an endpoint's keys, without their secrets.
func (c *Client) ListEndpointKeys(ctx context.Context, id string) ([]EndpointKey, error) {
	path, err := endpointPath(id, "keys")
	if err != nil {
		return nil, err
	}
	var out struct {
		Keys []EndpointKey `json:"keys"`
	}
	if err := c.endpointJSON(ctx, &request{method: http.MethodGet, path: path}, &out); err != nil {
		return nil, err
	}
	return out.Keys, nil
}

// CreateEndpointKey creates a key for an endpoint. Its Secret is returned
// only here. The call is not retried, so a failed call never leaves an
// unseen second key.
func (c *Client) CreateEndpointKey(ctx context.Context, id, name string) (*EndpointKey, error) {
	path, err := endpointPath(id, "keys")
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, invalidArgument("key name is required")
	}
	body := struct {
		Name string `json:"name"`
	}{name}
	var out EndpointKey
	if err := c.endpointJSON(ctx, &request{method: http.MethodPost, path: path, json: body}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RevokeEndpointKey revokes a key at once.
func (c *Client) RevokeEndpointKey(ctx context.Context, id, keyID string) error {
	if keyID == "" {
		return invalidArgument("key id is required")
	}
	path, err := endpointPath(id, "keys", keyID)
	if err != nil {
		return err
	}
	return c.endpointJSON(ctx, &request{method: http.MethodDelete, path: path, idempotent: true}, nil)
}
