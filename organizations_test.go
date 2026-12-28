package bonya

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestUseOrganization(t *testing.T) {
	f, c := newFake(t, map[string]fakeAnswer{
		"GET /v1/organizations": {body: `{"organizations":[
			{"organization_id":"org-me","name":"personal","personal":true},
			{"organization_id":"org-team","name":"Think-AI"},
			{"organization_id":"org-a","name":"twin"},
			{"organization_id":"org-b","name":"Twin"}]}`},
		"GET /v1/endpoints": {body: `{"endpoints":[]}`},
	})
	ctx := context.Background()

	org, err := c.UseOrganization(ctx, "think-ai")
	if err != nil || org.ID != "org-team" {
		t.Fatalf("by name: %+v, %v", org, err)
	}
	if _, err := c.ListEndpoints(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.last(t).org; got != "org-team" {
		t.Fatalf("sent organization %q", got)
	}

	for ref, kind := range map[string]error{"nope": ErrNotFound, "twin": ErrInvalidRequest, " ": ErrInvalidRequest} {
		if _, err := c.UseOrganization(ctx, ref); !errors.Is(err, kind) {
			t.Errorf("%q: got %v, want %v", ref, err, kind)
		}
		if c.OrganizationID() != "org-team" {
			t.Errorf("%q changed the organization to %q", ref, c.OrganizationID())
		}
	}

	if _, err := c.UseOrganization(ctx, "org-me"); err != nil || c.OrganizationID() != "org-me" {
		t.Fatalf("by id: %q, %v", c.OrganizationID(), err)
	}
}

func TestOrganizationIDFromEnv(t *testing.T) {
	newClient := func(opts ...Option) (*Client, error) {
		return NewClient(append([]Option{WithAPIKey("byk_test")}, opts...)...)
	}

	for _, empty := range []string{"", "  "} {
		t.Setenv("BONYA_ORGANIZATION_ID", empty)
		if _, err := newClient(); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("variable %q: got %v, want ErrInvalidRequest", empty, err)
		}
		if c, err := newClient(WithOrganizationID("org-1")); err != nil || c.OrganizationID() != "org-1" {
			t.Errorf("the option must win over variable %q: %v", empty, err)
		}
	}

	t.Setenv("BONYA_ORGANIZATION_ID", " org-env ")
	if c, err := newClient(); err != nil || c.OrganizationID() != "org-env" {
		t.Errorf("variable set: %v", err)
	}
	if _, err := newClient(WithOrganizationID("")); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty option: got %v, want ErrInvalidRequest", err)
	}

	os.Unsetenv("BONYA_ORGANIZATION_ID") // t.Setenv restores it
	if c, err := newClient(); err != nil || c.OrganizationID() != "" {
		t.Errorf("variable unset: %v", err)
	}
}
