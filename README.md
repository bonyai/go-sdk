# Bonya Go SDK

Go client for Bonya: sandboxes, GPU pods, and inference endpoints you can
call like any OpenAI-compatible model.

```bash
go get github.com/bonyai/go-sdk@latest
```

```go
import bonya "github.com/bonyai/go-sdk"
```

Requires Go 1.24 or newer.

## Quick start

Set your API key, then run a command in a new sandbox:

```bash
export BONYA_API_KEY=byk_...
```

```go
ctx := context.Background()

client, err := bonya.NewClient() // reads BONYA_API_KEY
if err != nil {
	log.Fatal(err)
}

sb, err := client.Create(ctx, bonya.CreateOptions{})
if err != nil {
	log.Fatal(err)
}
defer sb.Delete(ctx)

res, err := sb.Exec(ctx, "echo", "hello")
if err != nil {
	log.Fatal(err)
}
fmt.Print(res.Stdout) // hello
```

## Talk to a model: three lines

You have an inference endpoint and a key. Ask it a question:

```go
ai, _ := bonya.NewInference("https://my-llm-abc123.run.bonya.ai/v1", os.Getenv("BONYA_ENDPOINT_KEY"))
answer, err := ai.Ask(ctx, "Write a haiku about GPUs")
```

You don't need a Bonya API key for this. The URL and the endpoint key are
enough. More below in [Inference endpoints](#inference-endpoints).

## Configuration

`NewClient` takes options; each falls back to an environment variable.

| Option | Environment variable | Default |
| --- | --- | --- |
| `WithAPIKey(key)` | `BONYA_API_KEY` | required |
| `WithEndpoint(url)` | `BONYA_ENDPOINT` | the Bonya API |
| `WithOrganizationID(id)` | `BONYA_ORGANIZATION_ID` | your personal organization |
| `WithCABundle(path)` | `BONYA_CA_BUNDLE` | system roots |
| `WithTimeout(d)`, `WithMaxRetries(n)`, `WithHTTPClient(hc)` | | |

```go
client, err := bonya.NewClient(
	bonya.WithAPIKey("byk_..."),
	bonya.WithOrganizationID("org-..."),
)
```

An empty organization id, in the option or the variable, is an error rather than
a silent fallback to your personal organization.

To act on a team organization, switch by name or id:

```go
_, err = client.UseOrganization(ctx, "Acme")
```

## Sandboxes

```go
// From a public image, with environment variables.
sb, err := client.Create(ctx, bonya.CreateOptions{
	Name:  "build",
	Image: "python:3.12-slim",
	Env:   map[string]string{"MODE": "test"},
})

// Run a command and read its output.
res, err := sb.Exec(ctx, "python", "-c", "print(1 + 1)")
fmt.Println(res.Stdout, res.ExitCode)

// Files.
_, err = sb.WriteFile(ctx, "/app/hello.txt", []byte("hi"))
data, err := sb.ReadFile(ctx, "/app/hello.txt", 1<<20)
_, err = sb.Upload(ctx, "./local.csv", "/data/local.csv")
_, err = sb.Download(ctx, "/data/out.csv", "./out.csv")

// Find sandboxes again.
sb, err = client.Get(ctx, "sbx-...")
for sb, err := range client.ListAll(ctx, bonya.ListOptions{}) {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(sb.Name, sb.State)
}

// Clean up.
err = sb.Delete(ctx)
```

Calls that change something are safe to repeat. Set `IdempotencyKey` in the
options to make a retry return the first call's result.

### Preview URLs

Publish a port at an HTTPS URL. Private previews need a grant for each
browser:

```go
p, err := sb.CreatePreview(ctx, 3000, bonya.PreviewOptions{})
fmt.Println(p.URL)

grant, err := p.CreateGrant(ctx, 8*time.Hour)
fmt.Println(grant.ExchangeURL) // open it once, in the browser that should see the preview
```

Pass `Auth: bonya.PreviewPublic` for a preview anyone can open.

## GPU pods

A GPU pod is a sandbox with GPUs. Ask what can start, then request it:

```go
opts, err := client.GPUOptions(ctx)
for _, c := range opts.Choices {
	fmt.Println(c.Name, c.Type, c.Count, c.Available, c.Reason)
}

pod, err := client.Create(ctx, bonya.CreateOptions{
	Name:  "train",
	Image: "pytorch/pytorch:latest", // a GPU pod needs an image
	GPU:   &bonya.GPURequest{Type: "a10", Count: 1},
})
fmt.Println(pod.GPU) // the GPUs it has
```

List only GPU pods, or only sandboxes without GPUs, and see your totals:

```go
yes := true
page, err := client.List(ctx, bonya.ListOptions{GPU: &yes})

summary, err := client.Summary(ctx)
```

If your GPU limit is reached or no machine is free, `Create` fails with
`bonya.ErrLimitReached` or `bonya.ErrNoCapacity`
([Errors](#errors)).

## Inference endpoints

An endpoint serves a model at its own HTTPS URL with an OpenAI-compatible
API. Pick a model from the library or a Hugging Face repository.

### Create one

```go
models, err := client.ListEndpointModels(ctx) // the Bonya library

ep, key, err := client.CreateEndpoint(ctx, bonya.CreateEndpointOptions{
	Name:    "my-llm",
	ModelID: models[0].ID,
	// or: Repo: "Qwen/Qwen3-8B", then CheckEndpointModel(...) lists the GPUs it fits on
	// AcceptLicense: true, // for a model whose license needs confirming (see below)
})
fmt.Println(ep.URL)
fmt.Println(key.Secret) // the first key. It is shown once: save it
```

A model whose license is not on the permissive list needs you to confirm you
may deploy it. `CheckEndpointModel` reports it as `LicenseConfirmRequired`;
set `AcceptLicense: true` to create it, otherwise `CreateEndpoint` fails with a
validation error that names the license.

Loading a model takes a few minutes. Wait until a replica is ready. It fails
if the endpoint is failing or stopped, and gives up after 30 minutes:

```go
ep, err = client.WaitForEndpoint(ctx, ep.ID)
```

### Ask it

```go
ai, err := client.Inference(ctx, "my-llm", key.Secret) // by name or id
answer, err := ai.Ask(ctx, "Write a haiku about GPUs")
```

Without a `*Client`, use only the URL and key:

```go
ai, err := bonya.NewInference(ep.URL, os.Getenv(bonya.EndpointKeyEnv)) // BONYA_ENDPOINT_KEY
```

An endpoint with public access needs no key: pass an empty string.

### Stream the answer

```go
for text, err := range ai.AskStream(ctx, "Explain GPUs in one paragraph") {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(text)
}
```

### Keep the conversation

A `Conversation` remembers the turns and the system prompt:

```go
chat := ai.Conversation("Answer in French.")

a1, err := chat.Ask(ctx, "What is a GPU?")
a2, err := chat.Ask(ctx, "And a TPU?") // knows the first question

for text, err := range chat.AskStream(ctx, "Summarize that in a line") {
	// ...
}

chat.Reset() // forget the turns, keep the system prompt
```

### Embeddings, and full control

```go
vectors, err := ai.Embed(ctx, "first text", "second text") // [][]float64, in input order

resp, err := ai.Chat(ctx, bonya.ChatRequest{
	Messages:  []bonya.ChatMessage{{Role: "user", Content: "Hello"}},
	MaxTokens: 200,
})
fmt.Println(resp.Text(), resp.Usage)
```

`ChatStream` is the streaming form of `Chat`. `Do` sends any other request to
the endpoint's API.

### Use an OpenAI client

The endpoint speaks the OpenAI API. Give any OpenAI client these settings:

```go
cfg := ep.OpenAI()
// cfg.BaseURL = the endpoint's /v1 URL, cfg.Model = the endpoint name
// api key = the endpoint key
```

Or with curl:

```bash
curl "$ENDPOINT_URL/chat/completions" \
  -H "Authorization: Bearer $BONYA_ENDPOINT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"my-llm","messages":[{"role":"user","content":"Hello"}]}'
```

### Manage it

```go
ep, err = client.StopEndpoint(ctx, ep.ID)  // frees the GPUs; keeps the URL and keys
ep, err = client.StartEndpoint(ctx, ep.ID) // loads the model again
err = client.DeleteEndpoint(ctx, ep.ID)

key, err := client.CreateEndpointKey(ctx, ep.ID, "ci") // another key; shown once
```

Also available: `UpdateEndpoint`, `ListEndpoints`, replicas, logs and metrics,
and `ListEndpointKeys` / `RevokeEndpointKey`.

## Errors

Every failure is an `*bonya.Error`. You never need an HTTP status: test the
kind with `errors.Is`.

```go
_, err := client.Create(ctx, bonya.CreateOptions{Image: img, GPU: gpu})
switch {
case errors.Is(err, bonya.ErrLimitReached):
	// your organization's limit is reached (sandboxes, snapshots or GPUs)
case errors.Is(err, bonya.ErrNoCapacity):
	// no machine is free right now: retry later
case errors.Is(err, bonya.ErrNotFound):
	// it does not exist, or you cannot see it
case err != nil:
	log.Fatal(err)
}
```

Calls to an endpoint's URL map to the same kinds. A wrong key is
`ErrUnauthenticated`. A stopped endpoint is `ErrConflict`. An endpoint with no
ready replica is `ErrUnavailable`. The SDK retries only when the request never
reached the model.

## Command line

The [`bonya` CLI](https://github.com/bonyai/bonya-cli) is built on this SDK:
`bonya endpoint chat my-llm` is the same thing as the code above.
