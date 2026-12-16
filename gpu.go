package bonya

import (
	"context"
	"net/http"
)

// GPUChoice is one GPU machine a sandbox can ask for, available now or not.
type GPUChoice struct {
	// Type and Count are what to pass as CreateOptions.GPU.
	GPURequest
	Name     string `json:"name"`
	MemoryGB int64  `json:"memory_gb"`
	// VCPUs and RAMGB are the machine's, which a GPU sandbox has to itself.
	VCPUs int32 `json:"vcpus"`
	RAMGB int64 `json:"ram_gb"`
	// Available: it can be started now. If not, Reason says why.
	Available bool `json:"available"`
	// Plan: the organization's plan does not include it.
	Plan   bool   `json:"plan"`
	Reason string `json:"reason,omitempty"`
}

// GPUOptions is what GPUs a sandbox can be created with.
type GPUOptions struct {
	// Options are the combinations that can be started now (the same list
	// as ListGPUOptions).
	Options []GPURequest `json:"gpu_options"`
	// Choices are every GPU machine, with what stands in the way of the
	// ones that are not available.
	Choices []GPUChoice `json:"gpu_choices"`
}

// GPUOptions returns the GPU combinations that can be started now and every
// GPU machine with its availability.
func (c *Client) GPUOptions(ctx context.Context) (*GPUOptions, error) {
	var out GPUOptions
	if err := c.doJSON(ctx, &request{method: http.MethodGet, path: "/v1/sandbox/gpu-options"}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SandboxKindSummary counts one kind of sandbox.
type SandboxKindSummary struct {
	// States is the number of sandboxes in each state.
	States       map[State]int64 `json:"states"`
	RunningVCPUs int64           `json:"running_vcpus"`
	RunningGPUs  int64           `json:"running_gpus"`
}

// SandboxSummary counts the organization's sandboxes without listing them.
// Job and runner sandboxes are left out, as in List.
type SandboxSummary struct {
	// Sandboxes are the sandboxes without GPUs.
	Sandboxes SandboxKindSummary `json:"sandboxes"`
	// GPUPods are the sandboxes with GPUs.
	GPUPods SandboxKindSummary `json:"gpu_pods"`
	// LimitsUsage is what counts against the plan's limits.
	LimitsUsage struct {
		RunningSandboxes int64 `json:"running_sandboxes"`
		GPUs             int64 `json:"gpus"`
	} `json:"limits_usage"`
}

// Summary counts the organization's sandboxes and GPU pods by state, and what
// counts against the plan's limits.
func (c *Client) Summary(ctx context.Context) (*SandboxSummary, error) {
	var out SandboxSummary
	if err := c.doJSON(ctx, &request{method: http.MethodGet, path: "/v1/sandbox/summary"}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
