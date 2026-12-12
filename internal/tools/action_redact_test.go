package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
)

func TestViewActionRedactsUploadTokens(t *testing.T) {
	payload := json.RawMessage(`{"course_id":"11111111-1111-1111-1111-111111111111","files":[{"filename":"slides.pdf","upload_token":"very-long-signed-upload-token-payload"}]}`)
	view := viewAction(dbq.Action{
		ActionType: "document.create",
		Payload:    payload,
	})
	got := string(view.Payload)
	if strings.Contains(got, "very-long-signed-upload-token-payload") {
		t.Fatalf("upload_token leaked in action view payload: %s", got)
	}
	if !strings.Contains(got, `"[redacted]"`) {
		t.Fatalf("expected [redacted] in action view payload: %s", got)
	}
}
