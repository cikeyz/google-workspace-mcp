package services

import (
	"reflect"
	"testing"
)

func TestHostedCapabilityArgsMapsChatSearchContract(t *testing.T) {
	got := hostedCapabilityArgs("google_chat_search_messages", map[string]any{
		"query":       "birthday",
		"max_results": 5,
		"page_token":  "next",
	})
	want := map[string]any{
		"searchParameters": map[string]any{"keywords": []string{"birthday"}},
		"pageSize":         5,
		"pageToken":        "next",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mapped chat arguments = %#v, want %#v", got, want)
	}
}

func TestHostedCapabilityArgsMapsSharedDriveID(t *testing.T) {
	got := hostedCapabilityArgs("google_drive_get_shared_drive_metadata", map[string]any{"drive_id": "drive-1"})
	want := map[string]any{"sharedDriveId": "drive-1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mapped shared-drive arguments = %#v, want %#v", got, want)
	}
}

func TestHostedCapabilityArgsPreservesCanonicalChatSearchParameters(t *testing.T) {
	parameters := map[string]any{"keywords": []string{"invoice"}, "hasAttachment": true}
	got := hostedCapabilityArgs("google_chat_search_messages", map[string]any{
		"searchParameters": parameters,
		"pageSize":         10,
	})
	if !reflect.DeepEqual(got["searchParameters"], parameters) || got["pageSize"] != 10 {
		t.Fatalf("canonical chat arguments changed = %#v", got)
	}
}

func TestHostedCapabilityArgsSuppliesRequiredEmptyChatSearchParameters(t *testing.T) {
	got := hostedCapabilityArgs("google_chat_search_messages", map[string]any{})
	if parameters, ok := got["searchParameters"].(map[string]any); !ok || len(parameters) != 0 {
		t.Fatalf("empty chat search parameters = %#v", got["searchParameters"])
	}
}
