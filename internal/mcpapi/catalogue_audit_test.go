package mcpapi

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/pipeline"
	"github.com/AIShie-Education/AIShie-Core/internal/tool"
	"github.com/AIShie-Education/AIShie-Core/internal/tools"
)

func testCatalogue(t *testing.T) *mcpCatalogue {
	t.Helper()
	reg := tool.NewRegistry()
	p := pipeline.New(nil, reg, pipeline.Config{})
	tools.RegisterAll(reg, tools.Deps{Pipeline: p})
	return buildMCPCatalogue(reg)
}

func makeSeat(perms ...domain.Perm) *domain.Member {
	m := &domain.Member{
		ID:       uuid.New(),
		CourseID: uuid.New(),
		ActorID:  uuid.New(),
		Perms:    map[domain.Perm]domain.Level{},
	}
	for _, p := range perms {
		m.Perms[p] = domain.Autonomous
	}
	return m
}

func toolMap(list []*mcp.Tool) map[string]*mcp.Tool {
	out := make(map[string]*mcp.Tool, len(list))
	for _, tl := range list {
		out[tl.Name] = tl
	}
	return out
}

func schemaPropsAndEnum(t *testing.T, tl *mcp.Tool, dispatchField string) (map[string]any, []string) {
	t.Helper()
	raw, err := json.Marshal(tl.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	var enum []string
	if dispatchField != "" {
		if df, ok := s.Properties[dispatchField].(map[string]any); ok {
			enum = toStringSlice(df["enum"])
		}
	}
	return s.Properties, enum
}

func TestCatalogueAnnotationsAndSchemas(t *testing.T) {
	cat := testCatalogue(t)
	totalBytes := 0
	llmBytes := 0
	type llmTool struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema any    `json:"inputSchema"`
	}
	for _, rt := range cat.ordered {
		tl := rt.Full
		b, err := json.Marshal(tl)
		if err != nil {
			t.Fatalf("%s: marshal: %v", tl.Name, err)
		}
		totalBytes += len(b)
		lb, _ := json.Marshal(llmTool{Name: tl.Name, Description: tl.Description, InputSchema: tl.InputSchema})
		llmBytes += len(lb)

		if tl.Annotations == nil {
			t.Fatalf("%s: missing Annotations", tl.Name)
		}
		if tl.Annotations.OpenWorldHint == nil || *tl.Annotations.OpenWorldHint {
			t.Errorf("%s: OpenWorldHint = %v, want false", tl.Name, tl.Annotations.OpenWorldHint)
		}
		if tl.Annotations.DestructiveHint == nil {
			t.Errorf("%s: DestructiveHint is nil", tl.Name)
		} else if tl.Annotations.ReadOnlyHint && *tl.Annotations.DestructiveHint {
			t.Errorf("%s: ReadOnlyHint and DestructiveHint both true", tl.Name)
		}
		if tl.Annotations.Title != "" {
			t.Errorf("%s: Title = %q, want empty", tl.Name, tl.Annotations.Title)
		}
		if len(strings.Fields(tl.Description)) > 25 {
			t.Errorf("%s: description too long (%d words): %q", tl.Name, len(strings.Fields(tl.Description)), tl.Description)
		}

		props, _ := schemaPropsAndEnum(t, tl, rt.DispatchField)
		for k, v := range props {
			vm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if len(vm) == 0 {
				t.Errorf("%s.%s is empty schema {}", tl.Name, k)
			}
			if items, ok := vm["items"].(map[string]any); ok {
				if subProps, ok := items["properties"].(map[string]any); ok {
					for sk, sv := range subProps {
						if svm, ok := sv.(map[string]any); ok && len(svm) == 0 {
							t.Errorf("%s.%s[].%s is empty schema {}", tl.Name, k, sk)
						}
					}
				}
			}
		}
	}
	avgLLM := float64((llmBytes+3)/4) / float64(len(cat.ordered))
	t.Logf("full catalogue serialized bytes: %d (~%d tokens), llm bytes: %d (avg %.1f tokens/tool)", totalBytes, totalBytes/4, llmBytes, avgLLM)
	if avgLLM > 135.0 {
		t.Errorf("average LLM tokens/tool %.1f exceeds 135.0 budget", avgLLM)
	}

	if strings.Contains(cat.byName["course_update_details"].Full.Description, "time zone") {
		t.Errorf("course_update_details description still mentions time zone: %q", cat.byName["course_update_details"].Full.Description)
	}
	gradeProps, _ := schemaPropsAndEnum(t, cat.byName["grade_read"].Full, "view")
	if sm, _ := gradeProps["student_member_id"].(map[string]any); !strings.Contains(sm["description"].(string), "req: gradebook") {
		t.Errorf("grade_read.student_member_id description = %v, want 'req: gradebook' hint", sm["description"])
	}
	eventProps, _ := schemaPropsAndEnum(t, cat.byName["event_list"].Full, "")
	if ss, _ := eventProps["since_seq"].(map[string]any); ss["description"] != "after sequence number" {
		t.Errorf("event_list.since_seq description = %v, want 'after sequence number'", ss["description"])
	}
}

func TestFilterCatalogueAgentVsHumanAndMemory(t *testing.T) {
	cat := testCatalogue(t)
	activeActor := domain.Actor{ID: uuid.New(), Status: domain.ActorActive}

	t.Run("agent without memory", func(t *testing.T) {
		snap := permissionSnapshot{
			actor:     activeActor,
			actorKind: "agent",
			liveSeats: []*domain.Member{makeSeat(domain.PermDocumentRead, domain.PermConversationAnswer)},
		}
		got := toolMap(filterCatalogue(snap, cat, false))
		for _, forbidden := range []string{
			"oauth_client_list", "oauth_client_manage",
			"agent_read", "agent_manage",
			"peer_review_submit", "member_reset_password",
			"conversation_export", "conversation_export_file",
			"memory_read", "memory_write",
		} {
			if got[forbidden] != nil {
				t.Errorf("agent without memory should not see %s", forbidden)
			}
		}
		if cm := got["credential_manage"]; cm == nil {
			t.Fatal("credential_manage missing for agent")
		} else {
			_, enum := schemaPropsAndEnum(t, cm, "action")
			if !slices.Equal(enum, []string{"issue_token", "revoke"}) {
				t.Errorf("credential_manage actions = %v, want [issue_token revoke]", enum)
			}
			if strings.Contains(cm.Description, "password") {
				t.Errorf("credential_manage description mentions password: %q", cm.Description)
			}
		}
		if al := got["action_list"]; al == nil {
			t.Fatal("action_list missing")
		} else {
			_, enum := schemaPropsAndEnum(t, al, "view")
			if !slices.Equal(enum, []string{"mine"}) {
				t.Errorf("action_list views = %v, want [mine]", enum)
			}
			if strings.Contains(al.Description, "pending proposals") || strings.Contains(al.Description, "awaiting review") {
				t.Errorf("action_list description stale: %q", al.Description)
			}
		}
		if cr := got["course_read"]; cr == nil {
			t.Fatal("course_read missing")
		} else {
			_, enum := schemaPropsAndEnum(t, cr, "view")
			if !slices.Equal(enum, []string{"get"}) {
				t.Errorf("course_read views = %v, want [get]", enum)
			}
			if strings.Contains(cr.Description, "administration") {
				t.Errorf("course_read description stale: %q", cr.Description)
			}
		}
		if dr := got["department_read"]; dr == nil {
			t.Fatal("department_read missing")
		} else {
			_, enum := schemaPropsAndEnum(t, dr, "view")
			if !slices.Equal(enum, []string{"list", "tree"}) {
				t.Errorf("department_read views = %v, want [list tree]", enum)
			}
			if strings.Contains(dr.Description, "administrators") {
				t.Errorf("department_read description stale: %q", dr.Description)
			}
		}
	})

	t.Run("agent with memory", func(t *testing.T) {
		snap := permissionSnapshot{
			actor:     activeActor,
			actorKind: "agent",
		}
		got := toolMap(filterCatalogue(snap, cat, true))
		if got["memory_read"] == nil || got["memory_write"] == nil {
			t.Errorf("agent with memory enabled should see memory_read and memory_write")
		}
	})

	t.Run("human sees oauth_client tools", func(t *testing.T) {
		snap := permissionSnapshot{
			actor:     activeActor,
			actorKind: "human",
		}
		got := toolMap(filterCatalogue(snap, cat, true))
		if got["oauth_client_list"] == nil || got["oauth_client_manage"] == nil {
			t.Errorf("human should see oauth_client_list and oauth_client_manage")
		}
		if got["memory_read"] != nil || got["memory_write"] != nil {
			t.Errorf("human should not see agent-only memory tools")
		}
	})

	t.Run("destructiveHint drops when destructive action cropped", func(t *testing.T) {
		snap := permissionSnapshot{
			actor:     activeActor,
			actorKind: "agent",
			liveSeats: []*domain.Member{makeSeat(domain.PermDocumentWrite)},
		}
		got := toolMap(filterCatalogue(snap, cat, false))
		dw := got["document_write"]
		if dw == nil {
			t.Fatal("document_write missing")
		}
		if dw.Annotations.DestructiveHint == nil || !*dw.Annotations.DestructiveHint {
			t.Errorf("document_write with archive should have DestructiveHint=true")
		}
		// assignment_write without delete perm is not exposed, so test credential_manage with only issue_token:
		// simulate a single-op cropped tool via buildMCPTool directly.
		aw := cat.byName["assignment_write"]
		nonDestructive := buildMCPTool(aw, aw.Ops[:4]) // create, update, publish, unpublish (no delete)
		if nonDestructive.Annotations.DestructiveHint == nil || *nonDestructive.Annotations.DestructiveHint {
			t.Errorf("assignment_write without delete should have DestructiveHint=false")
		}
	})
}

func TestUnpackArgsStripsAdjacentViewFields(t *testing.T) {
	cat := testCatalogue(t)
	rt := cat.byName["document_read"]

	raw, _ := json.Marshal(map[string]any{
		"view":        "file",
		"course_id":   uuid.New(),
		"document_id": uuid.New(),
		"version_id":  uuid.New(),
		"file_id":     uuid.New(),
		"part":        1,
	})
	rest, target, _, _, err := unpackArgs(raw, rt)
	if err != nil {
		t.Fatalf("unpackArgs: %v", err)
	}
	if target.Name != "document.file" {
		t.Fatalf("target = %s, want document.file", target.Name)
	}
	var out map[string]any
	if err := json.Unmarshal(rest, &out); err != nil {
		t.Fatal(err)
	}
	if _, hasPart := out["part"]; hasPart {
		t.Errorf("part should be stripped for document.file, got %s", rest)
	}
	if _, hasVersion := out["version_id"]; !hasVersion {
		t.Errorf("version_id should be preserved for document.file, got %s", rest)
	}

	// Truly unknown fields must still be preserved so pipeline rejects them.
	rawBogus, _ := json.Marshal(map[string]any{
		"view":        "file",
		"course_id":   uuid.New(),
		"document_id": uuid.New(),
		"file_id":     uuid.New(),
		"bogus":       1,
	})
	restBogus, _, _, _, err := unpackArgs(rawBogus, rt)
	if err != nil {
		t.Fatalf("unpackArgs bogus: %v", err)
	}
	if !strings.Contains(string(restBogus), `"bogus"`) {
		t.Errorf("bogus field should not be stripped: %s", restBogus)
	}
}
