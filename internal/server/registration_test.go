package server

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestRegistration pins the registered surface so the hard-coded counts in
// New and the README stay honest, and enforces the tool-description shape.
func TestRegistration(t *testing.T) {
	ctx := context.Background()
	srv := New(athleteStub{})

	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := srv.MCPServer().Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(tools.Tools); got != 16 {
		t.Errorf("registered %d tools, want 16 (update New's log line, README, CLAUDE.md)", got)
	}
	for _, tool := range tools.Tools {
		for _, marker := range []string{"Use when", "Parameters", "Returns"} {
			if !strings.Contains(tool.Description, marker) {
				t.Errorf("tool %s description lacks %q", tool.Name, marker)
			}
		}
		a := tool.Annotations
		if a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("tool %s must be annotated read-only and non-destructive: %+v", tool.Name, a)
		}
	}

	prompts, err := session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(prompts.Prompts); got != 4 {
		t.Errorf("registered %d prompts, want 4", got)
	}
	resources, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := session.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(resources.Resources) + len(templates.ResourceTemplates); got != 4 {
		t.Errorf("registered %d resources (incl. templates), want 4", got)
	}
}
