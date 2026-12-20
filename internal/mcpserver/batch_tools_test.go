package mcpserver

import (
	"context"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
)

func TestBatchReadToolKnownRejectsMutations(t *testing.T) {
	if !batchReadToolKnown("google_drive_search") {
		t.Fatal("Drive search was not recognized as read-only")
	}
	if batchReadToolKnown("google_drive_delete") {
		t.Fatal("Drive delete was accepted as read-only")
	}
	if !batchReadToolKnown("google_gmail_get_draft") {
		t.Fatal("hosted Gmail read classification unexpectedly rejected")
	}
	if !batchMutationToolKnown("google_gmail_create_draft") {
		t.Fatal("hosted Gmail mutation was not recognized")
	}
	if batchMutationToolKnown("google_gmail_get_draft") {
		t.Fatal("hosted Gmail read was classified as a mutation")
	}
}

func TestBatchReadClassifiesHostedOnlyMutationAsApprovalRequired(t *testing.T) {
	server := &Server{Staged: staging.New(staging.DefaultTTL, staging.DefaultCapacity), Dispatcher: services.New(nil)}
	output := executeReadBatch(context.Background(), server, workspaceBatchInput{Calls: []BatchCall{{
		ID:   "mutation",
		Tool: "google_gmail_create_draft",
	}}})
	if len(output.Items) != 1 || output.Items[0].Error == nil {
		t.Fatalf("batch output = %#v, want one error item", output)
	}
	if output.Items[0].Error.Code != toolErrorApprovalRequired {
		t.Fatalf("error code = %q, want %q", output.Items[0].Error.Code, toolErrorApprovalRequired)
	}
}
