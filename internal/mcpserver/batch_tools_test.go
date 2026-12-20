package mcpserver

import "testing"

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
}
