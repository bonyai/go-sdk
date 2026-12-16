package bonya

import (
	"context"
	"errors"
	"testing"
)

const gpuSandboxJSON = `{"id":"sb-1","name":"pod","organization_id":"org-1","state":"running",
"created_at":"2026-12-01T10:00:00Z","gpu":{"type":"a10","count":2},"provisioning":true}`

func TestGPUSandboxFields(t *testing.T) {
	_, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/sandbox/sb-1": {body: gpuSandboxJSON},
		"GET /v1/sandbox/sb-2": {body: `{"id":"sb-2","state":"running","created_at":"2026-12-01T10:00:00Z"}`},
	})
	sb, err := c.Get(context.Background(), "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	if sb.GPU == nil || sb.GPU.Type != "a10" || sb.GPU.Count != 2 || !sb.Provisioning {
		t.Fatalf("gpu %+v provisioning %v", sb.GPU, sb.Provisioning)
	}
	plain, err := c.Get(context.Background(), "sb-2")
	if err != nil || plain.GPU != nil || plain.Provisioning {
		t.Fatalf("plain sandbox %+v %v", plain, err)
	}
}

func TestListGPUFilter(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/sandbox": {body: `{"sandboxes":[` + gpuSandboxJSON + `]}`},
	})
	ctx := context.Background()
	yes, no := true, false
	for _, tc := range []struct {
		gpu   *bool
		query string
	}{{nil, ""}, {&yes, "gpu=true"}, {&no, "gpu=false"}} {
		page, err := c.List(ctx, ListOptions{GPU: tc.gpu})
		if err != nil || len(page.Sandboxes) != 1 || page.Sandboxes[0].GPU == nil {
			t.Fatalf("list %+v %v", page, err)
		}
		if got := f.last(t).query; got != tc.query {
			t.Fatalf("query %q, want %q", got, tc.query)
		}
	}
	for sb, err := range c.ListAll(ctx, ListOptions{GPU: &yes}) {
		if err != nil || sb.ID != "sb-1" {
			t.Fatalf("list all %+v %v", sb, err)
		}
	}
	if got := f.last(t).query; got != "gpu=true" {
		t.Fatalf("list all query %q", got)
	}
}

func TestGPUOptionsAndSummary(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/sandbox/gpu-options": {body: `{"gpu_options":[{"type":"a10","count":1}],"gpu_choices":[
			{"type":"a10","count":1,"name":"1x A10","memory_gb":24,"vcpus":8,"ram_gb":32,"available":true,"plan":false},
			{"type":"a100","count":4,"name":"4x A100","memory_gb":160,"vcpus":48,"ram_gb":340,"available":false,"plan":true,"reason":"not in your plan"}]}`},
		"GET /v1/sandbox/summary": {body: `{"sandboxes":{"states":{"running":3},"running_vcpus":6,"running_gpus":0},
			"gpu_pods":{"states":{"running":1,"cold":2},"running_vcpus":8,"running_gpus":2},
			"limits_usage":{"running_sandboxes":4,"gpus":2}}`},
	})
	ctx := context.Background()
	opts, err := c.GPUOptions(ctx)
	if err != nil || len(opts.Options) != 1 || len(opts.Choices) != 2 {
		t.Fatalf("options %+v %v", opts, err)
	}
	if ch := opts.Choices[1]; ch.Type != "a100" || ch.Count != 4 || ch.Available || !ch.Plan || ch.Reason == "" || ch.MemoryGB != 160 {
		t.Fatalf("choice %+v", ch)
	}
	old, err := c.ListGPUOptions(ctx)
	if err != nil || len(old) != 1 || old[0].Type != "a10" {
		t.Fatalf("ListGPUOptions %+v %v", old, err)
	}

	sum, err := c.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if f.last(t).path != "/v1/sandbox/summary" {
		t.Fatalf("path %q", f.last(t).path)
	}
	if sum.GPUPods.RunningGPUs != 2 || sum.GPUPods.States[StateCold] != 2 || sum.Sandboxes.States[StateRunning] != 3 ||
		sum.LimitsUsage.GPUs != 2 || sum.LimitsUsage.RunningSandboxes != 4 {
		t.Fatalf("summary %+v", sum)
	}
}

func TestGPUCreateErrors(t *testing.T) {
	for code, kind := range map[string]error{
		"gpu_limit_exceeded":       ErrLimitReached,
		"gpu_capacity_unavailable": ErrNoCapacity,
	} {
		status := 403
		if kind == ErrNoCapacity {
			status = 503
		}
		_, c := newFake(t, map[string]fakeAnswer{"POST /v1/sandbox": problemAnswer(status, code, "no")})
		_, err := c.Create(context.Background(), CreateOptions{Image: "img", GPU: &GPURequest{Type: "a10", Count: 1}})
		var e *Error
		if !errors.Is(err, kind) || !errors.As(err, &e) || e.Code != code {
			t.Errorf("%s: err = %v", code, err)
		}
	}
}
