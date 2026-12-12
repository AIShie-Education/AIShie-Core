package mcpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AIShie-Education/AIShie-Core/internal/auth"
	"github.com/AIShie-Education/AIShie-Core/internal/db"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/httpapi"
	"github.com/AIShie-Education/AIShie-Core/internal/oauth"
	"github.com/AIShie-Education/AIShie-Core/internal/pipeline"
	"github.com/AIShie-Education/AIShie-Core/internal/testkit"
	"github.com/AIShie-Education/AIShie-Core/internal/tool"
	"github.com/AIShie-Education/AIShie-Core/internal/tools"
)

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func newFilterServer(t *testing.T, students int, memory bool) (*testkit.CS101, *httptest.Server, *oauth.Service) {
	t.Helper()
	var c *testkit.CS101
	if memory {
		c = testkit.NewCS101WithDeps(t, students, func(d *tools.Deps) { d.Memory.Enabled = true })
	} else {
		c = testkit.NewCS101(t, students)
	}
	latest, err := db.LatestEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	svc := oauth.NewService(c.Pool)
	authn := auth.NewAuthenticator(c.Pool, time.Hour)
	srv := httptest.NewServer(httpapi.NewHandler(httpapi.Deps{
		Pool: c.Pool, LatestSchema: latest, Pipeline: c.P, Auth: authn, OAuth: svc, PublicURL: "https://lms.example.edu",
		MCP: NewHandler(Deps{Pipeline: c.P, Auth: authn, OAuth: svc, Memory: memory, PublicURL: "https://lms.example.edu"}),
	}))
	t.Cleanup(srv.Close)
	return c, srv, svc
}

func tokenForActor(t *testing.T, c *testkit.CS101, actor uuid.UUID) string {
	t.Helper()
	ctx := context.Background()
	q := dbq.New(c.Pool)
	row, err := q.GetActor(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != "agent" {
		sess, err := auth.NewAuthenticator(c.Pool, time.Hour).StartSession(ctx, actor, "filter test")
		if err != nil {
			t.Fatal(err)
		}
		return sess.Token
	}
	tok, _, err := auth.IssueToken(ctx, q, actor, nil, "filter test", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok.Full
}

func oauthTokenForAgent(t *testing.T, c *testkit.CS101, srv *httptest.Server, agent uuid.UUID, scopes string) string {
	t.Helper()
	type clientSecret struct {
		Client struct {
			ClientID uuid.UUID `json:"client_id"`
		} `json:"client"`
		ClientSecret string `json:"client_secret"`
	}
	created := testkit.Result[clientSecret](t, c.MustCall(c.Root, "oauth_client.create", map[string]any{
		"agent_id": agent,
		"label":    "filter-test-" + uuid.NewString(),
		"scopes":   strings.Fields(scopes),
	}, "oauth-"+uuid.NewString()))
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {created.Client.ClientID.String()},
		"client_secret": {created.ClientSecret},
		"scope":         {scopes},
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != 200 || out.AccessToken == "" {
		t.Fatalf("issue oauth token: status=%d err=%v", res.StatusCode, err)
	}
	return out.AccessToken
}

func listMCPTools(t *testing.T, srv *httptest.Server, bearer string) ([]*mcp.Tool, map[string]*mcp.Tool) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "filter-test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             srv.URL + httpapi.MCPPath,
		HTTPClient:           &http.Client{Transport: bearerRT{bearer}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	byName := map[string]*mcp.Tool{}
	var ordered []*mcp.Tool
	for tl, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		byName[tl.Name] = tl
		ordered = append(ordered, tl)
	}
	return ordered, byName
}

func schemaPropEnum(t *testing.T, tl *mcp.Tool, field string) []string {
	t.Helper()
	raw, err := json.Marshal(tl.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s.Properties[field].Enum
}

func denyAllCoursePerms(c *testkit.CS101, memberID uuid.UUID) {
	c.Exec(`UPDATE course_member SET
		perm_document_read = 'denied',
		perm_document_read_draft = 'denied',
		perm_document_write = 'denied',
		perm_rubric_read = 'denied',
		perm_assignment_write = 'denied',
		perm_submission_read = 'denied',
		perm_submission_write = 'denied',
		perm_grade_read = 'denied',
		perm_grade_submit = 'denied',
		perm_grade_post = 'denied',
		perm_member_read = 'denied',
		perm_member_manage = 'denied',
		perm_action_decide = 'denied',
		perm_agent_delegate = 'denied',
		perm_conversation_ask = 'denied',
		perm_conversation_answer = 'denied',
		perm_member_invite = 'denied'
		WHERE id = $1`, memberID)
}

func TestFilterOAuthScopeAndUnseatedActor(t *testing.T) {
	c, srv, _ := newFilterServer(t, 1, false)

	// Unseated agent gets only CallerKind-compatible Self tools, no course/admin/platform tools.
	unseated := c.Actor("agent", "unseated")
	_, unseatedMap := listMCPTools(t, srv, tokenForActor(t, c, unseated))
	for _, want := range []string{"me_read", "credential_manage", "term_list", "preset_list"} {
		if unseatedMap[want] == nil {
			t.Errorf("unseated agent missing self tool %q", want)
		}
	}
	for _, hidden := range []string{"memory_read", "memory_write", "oauth_client_list", "oauth_client_manage"} {
		if unseatedMap[hidden] != nil {
			t.Errorf("unseated agent with memory disabled unexpectedly offered %q", hidden)
		}
	}
	if got := schemaPropEnum(t, unseatedMap["credential_manage"], "action"); !slices.Equal(got, []string{"issue_token", "revoke"}) {
		t.Errorf("unseated agent credential_manage actions = %v, want [issue_token revoke]", got)
	}
	for _, hidden := range []string{"course_read", "grade_read", "grade_write", "submission_read", "agent_manage", "department_manage", "sso_read"} {
		if unseatedMap[hidden] != nil {
			t.Errorf("unseated agent unexpectedly offered %q", hidden)
		}
	}

	// OAuth mcp.read exposes only ReadOnlyHint=true tools.
	readTok := oauthTokenForAgent(t, c, srv, c.Grader, "mcp.read")
	readList, readMap := listMCPTools(t, srv, readTok)
	for _, tl := range readList {
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			t.Errorf("mcp.read offered non-read tool %q", tl.Name)
		}
	}
	for _, want := range []string{"me_read", "submission_read", "materials_search", "document_read", "event_list"} {
		if readMap[want] == nil {
			t.Errorf("mcp.read missing read tool %q", want)
		}
	}
	for _, hidden := range []string{"grade_write", "credential_manage", "memory_write", "action_withdraw", "submission_write"} {
		if readMap[hidden] != nil {
			t.Errorf("mcp.read unexpectedly offered write tool %q", hidden)
		}
	}

	// OAuth mcp.read mcp.write restores the writes permitted on Grader's seat.
	rwTok := oauthTokenForAgent(t, c, srv, c.Grader, "mcp.read mcp.write")
	_, rwMap := listMCPTools(t, srv, rwTok)
	if rwMap["grade_write"] == nil || rwMap["credential_manage"] == nil {
		t.Fatalf("mcp.read mcp.write missing write tools (grade_write=%v credential_manage=%v)", rwMap["grade_write"] != nil, rwMap["credential_manage"] != nil)
	}
}

func TestFilterPlatformDepartmentAndRootPermissions(t *testing.T) {
	c, srv, _ := newFilterServer(t, 0, false)

	// Department admin gets Admin-gated tools (including limited actor lookup/invite and course list),
	// not Platform-only tools.
	deptID := testkit.Result[struct {
		ID uuid.UUID `json:"id"`
	}](t, c.MustCall(c.Root, "department.create", map[string]any{"name": "CS Dept"}, "make-dept")).ID
	deptAdmin := c.Actor("human", "DeptAdmin")
	c.MustCall(c.Root, "department.add_admin", map[string]any{"dept_id": deptID, "actor_id": deptAdmin}, "add-dept-admin")

	_, deptMap := listMCPTools(t, srv, tokenForActor(t, c, deptAdmin))
	for _, want := range []string{"actor_read", "actor_credential_manage", "department_manage", "course_read", "course_admin_manage", "conversation_export", "conversation_export_file"} {
		if deptMap[want] == nil {
			t.Errorf("department admin missing %q", want)
		}
	}
	if got := schemaPropEnum(t, deptMap["actor_read"], "view"); !slices.Equal(got, []string{"lookup"}) {
		t.Errorf("department admin actor_read views = %v, want [lookup]", got)
	}
	if got := schemaPropEnum(t, deptMap["actor_credential_manage"], "action"); !slices.Equal(got, []string{"invite", "invite_new"}) {
		t.Errorf("department admin actor_credential_manage actions = %v, want [invite invite_new]", got)
	}
	if got := schemaPropEnum(t, deptMap["course_read"], "view"); !slices.Equal(got, []string{"list"}) {
		t.Errorf("department admin course_read views = %v, want [list]", got)
	}
	if got := schemaPropEnum(t, deptMap["department_read"], "view"); !slices.Contains(got, "admins") {
		t.Errorf("department admin department_read views = %v, want admins included", got)
	}
	for _, hidden := range []string{"actor_manage", "term_create", "preset_write", "service_credential_read", "service_credential_manage", "sso_read", "sso_manage", "transcription_admin_read", "transcription_admin_update", "transcription_admin_test"} {
		if deptMap[hidden] != nil {
			t.Errorf("department admin unexpectedly offered platform-only tool %q", hidden)
		}
	}

	// Non-root platform admin gets all Platform tools (including actor_manage and service_credential_manage).
	platAdmin := c.Actor("human", "PlatAdmin")
	c.Exec(`UPDATE actor SET platform_role = 'admin' WHERE id = $1`, platAdmin)
	_, platMap := listMCPTools(t, srv, tokenForActor(t, c, platAdmin))
	for _, want := range []string{"actor_manage", "term_create", "preset_write", "service_credential_read", "service_credential_manage", "sso_read", "sso_manage", "transcription_admin_read", "transcription_admin_update", "transcription_admin_test"} {
		if platMap[want] == nil {
			t.Errorf("platform admin missing %q", want)
		}
	}
	if got := schemaPropEnum(t, platMap["service_credential_manage"], "action"); !slices.Equal(got, []string{"issue", "revoke"}) {
		t.Errorf("platform admin service_credential_manage actions = %v, want [issue revoke]", got)
	}

	// Root gets full Platform access too.
	_, rootMap := listMCPTools(t, srv, tokenForActor(t, c, c.Root))
	if got := schemaPropEnum(t, rootMap["service_credential_manage"], "action"); !slices.Equal(got, []string{"issue", "revoke"}) {
		t.Errorf("root service_credential_manage actions = %v, want [issue revoke]", got)
	}
}

func TestFilterCrossCourseUnionAndSplitCourseNonSatisfaction(t *testing.T) {
	c, srv, _ := newFilterServer(t, 0, false)
	courseB := c.World.Course("CS202")
	multi := c.Actor("agent", "multi-course")
	seatA := c.Member(c.Course, multi, "student")
	seatB := c.Member(courseB, multi, "student")
	denyAllCoursePerms(c, seatA)
	denyAllCoursePerms(c, seatB)

	// Seat A grants only grade_submit; Seat B grants only grade_post + member_read.
	c.Exec(`UPDATE course_member SET perm_grade_submit = 'confirm_required' WHERE id = $1`, seatA)
	c.Exec(`UPDATE course_member SET perm_grade_post = 'confirm_required', perm_member_read = 'autonomous' WHERE id = $1`, seatB)

	tok := tokenForActor(t, c, multi)
	_, m := listMCPTools(t, srv, tok)

	// Single-perm tools take the union across courses.
	if m["member_read"] == nil {
		t.Fatal("member_read should be exposed via Seat B")
	}
	if got := schemaPropEnum(t, m["grade_write"], "action"); !slices.Equal(got, []string{"submit", "adjust"}) {
		t.Errorf("split-course grade_write actions = %v, want [submit adjust] (no regrade)", got)
	}
	if got := schemaPropEnum(t, m["grade_release"], "action"); !slices.Equal(got, []string{"post", "undo_ungraded_as_zero"}) {
		t.Errorf("split-course grade_release actions = %v, want [post undo_ungraded_as_zero] (no apply_peer)", got)
	}
	// Multi-perm tools requiring grade_submit AND grade_post on the SAME seat must NOT appear.
	if m["grade_total_manage"] != nil {
		t.Errorf("grade_total_manage unexpectedly exposed when grade_submit and grade_post are on different courses")
	}

	// Granting grade_submit on Seat B too satisfies both perms in one seat -> exposes regrade, apply_peer, and grade_total_manage.
	c.Exec(`UPDATE course_member SET perm_grade_submit = 'confirm_required' WHERE id = $1`, seatB)
	_, mAfter := listMCPTools(t, srv, tok)
	if mAfter["grade_total_manage"] == nil {
		t.Errorf("grade_total_manage missing once Seat B has both grade_submit and grade_post")
	}
	if got := schemaPropEnum(t, mAfter["grade_write"], "action"); !slices.Equal(got, []string{"submit", "regrade", "adjust"}) {
		t.Errorf("grade_write actions after same-seat satisfaction = %v", got)
	}
	if got := schemaPropEnum(t, mAfter["grade_release"], "action"); !slices.Equal(got, []string{"post", "undo_ungraded_as_zero", "apply_peer"}) {
		t.Errorf("grade_release actions after same-seat satisfaction = %v", got)
	}
}

func TestFilterDelegatePrincipalCapPauseExpiryAndOwnAgents(t *testing.T) {
	c, srv, _ := newFilterServer(t, 1, false)

	// Delegate permission cap follows principal ceiling.
	del := c.OwnedAgent(c.Sato, "SatoDelegate")
	delSeat := c.Delegate(c.Course, del, c.SatoM, "grader",
		testkit.WithPerm(domain.PermGradeSubmit, domain.ConfirmRequired))
	delTok := tokenForActor(t, c, del)

	_, delMap := listMCPTools(t, srv, delTok)
	if delMap["grade_write"] == nil {
		t.Fatal("delegate should see grade_write when principal holds it")
	}
	c.Exec(`UPDATE course_member SET perm_grade_submit = 'denied' WHERE id = $1`, c.SatoM)
	_, delMap = listMCPTools(t, srv, delTok)
	if delMap["grade_write"] != nil {
		t.Fatal("delegate should lose grade_write when principal's perm_grade_submit becomes denied")
	}
	c.Exec(`UPDATE course_member SET perm_grade_submit = 'autonomous' WHERE id = $1`, c.SatoM)

	// Pausing principal makes delegate's seat non-live -> all course tools disappear.
	c.Exec(`UPDATE course_member SET status = 'paused' WHERE id = $1`, c.SatoM)
	_, delMap = listMCPTools(t, srv, delTok)
	if delMap["course_read"] != nil || delMap["event_list"] != nil || delMap["grade_write"] != nil {
		t.Fatal("delegate with paused principal still exposed course tools")
	}
	c.Exec(`UPDATE course_member SET status = 'active' WHERE id = $1`, c.SatoM)

	// Expiring delegate seat hides all course tools.
	c.Exec(`UPDATE course_member SET expires_at = now() - interval '1 minute' WHERE id = $1`, delSeat)
	_, delMap = listMCPTools(t, srv, delTok)
	if delMap["course_read"] != nil || delMap["event_list"] != nil || delMap["grade_write"] != nil {
		t.Fatal("expired delegate seat still exposed course tools")
	}

	// OwnAgents gate: student Yuki with no action_decide perm gains review/decide for her own seated agent
	// (while action_withdraw is already available via PermDocumentRead so any member can withdraw own proposals).
	yuki := c.Students[0]
	yukiTok := tokenForActor(t, c, yuki.Actor)
	_, yukiMap := listMCPTools(t, srv, yukiTok)
	if got := schemaPropEnum(t, yukiMap["action_list"], "view"); !slices.Equal(got, []string{"mine"}) {
		t.Fatalf("student without owned agent action_list views = %v, want [mine]", got)
	}
	if yukiMap["action_judge"] != nil || yukiMap["action_get"] != nil {
		t.Fatal("student without owned agent should not see action_judge/action_get")
	}

	yukiAgent := c.OwnedAgent(yuki.Actor, "YukiBot")
	c.Delegate(c.Course, yukiAgent, yuki.Member, "delegate")
	_, yukiMapAfter := listMCPTools(t, srv, yukiTok)
	if got := schemaPropEnum(t, yukiMapAfter["action_list"], "view"); !slices.Equal(got, []string{"mine", "proposed", "pending_review"}) {
		t.Errorf("student owning seated agent action_list views = %v", got)
	}
	for _, want := range []string{"action_get", "action_judge", "action_withdraw"} {
		if yukiMapAfter[want] == nil {
			t.Errorf("student owning seated agent missing %q via OwnAgents", want)
		}
	}
}

func TestFilterArchivedCourseNonSemanticAndHardGates(t *testing.T) {
	c, srv, _ := newFilterServer(t, 1, false)
	graderTok := tokenForActor(t, c, c.Grader)

	// PasswordChangeRequired (triggered while course is active) exposes ONLY credential_manage with action: ["set_password"].
	tempHuman := c.Students[0].Actor
	c.MustCall(c.Root, "actor.update", map[string]any{"actor_id": tempHuman, "login_id": "20260001"}, "set-login")
	if err := auth.SetPassword(context.Background(), dbq.New(c.Pool), tempHuman, "initial-password-123", time.Now()); err != nil {
		t.Fatal(err)
	}
	if resetOut := c.MustCall(c.Sato, "member.reset_password", map[string]any{"course_id": c.Course, "member_id": c.Students[0].Member}, "reset-pass"); resetOut.Status != domain.StatusExecuted {
		t.Fatalf("reset_password did not execute: %+v", resetOut)
	}
	tempList, tempMap := listMCPTools(t, srv, tokenForActor(t, c, tempHuman))
	if len(tempList) != 1 || tempMap["credential_manage"] == nil {
		t.Fatalf("password_change_required offered %d tools, want only credential_manage", len(tempList))
	}
	if got := schemaPropEnum(t, tempMap["credential_manage"], "action"); !slices.Equal(got, []string{"set_password"}) {
		t.Errorf("password_change_required credential_manage actions = %v, want [set_password]", got)
	}

	beforeList, _ := listMCPTools(t, srv, graderTok)
	beforeNames := make([]string, len(beforeList))
	for i, tl := range beforeList {
		beforeNames[i] = tl.Name
	}

	// Archiving the course must NOT semantically hide write tools in tools/list.
	c.Exec(`UPDATE course SET status = 'archived' WHERE id = $1`, c.Course)
	afterList, afterMap := listMCPTools(t, srv, graderTok)
	afterNames := make([]string, len(afterList))
	for i, tl := range afterList {
		afterNames[i] = tl.Name
	}
	if !slices.Equal(beforeNames, afterNames) || afterMap["grade_write"] == nil {
		t.Fatalf("archiving course altered tools/list (before=%d after=%d grade_write=%v)", len(beforeNames), len(afterNames), afterMap["grade_write"] != nil)
	}

	// Suspended actor gets 0 tools.
	c.Exec(`UPDATE actor SET status = 'suspended' WHERE id = $1`, c.Grader)
	suspList, _ := listMCPTools(t, srv, graderTok)
	if len(suspList) != 0 {
		t.Fatalf("suspended actor offered %d tools, want 0", len(suspList))
	}
}

var bpeChunkRe = regexp.MustCompile(`\{"|":"|":\{|":\[|","|\},"|\}\}|\],"|"\}|_[a-zA-Z0-9]+|[a-zA-Z0-9]+|[^\s\w]`)

func approxBPETokens(b []byte) int {
	return len(bpeChunkRe.FindAll(b, -1))
}

func legacyToolsSnapshot(reg *tool.Registry, withOutputSchema bool) []*mcp.Tool {
	var out []*mcp.Tool
	for _, t := range reg.Exposed() {
		if t.Gate.Service != "" {
			continue
		}
		rawIn, _ := json.Marshal(t.InputSchema)
		var in any = json.RawMessage(rawIn)
		if t.Kind == tool.Write {
			var s map[string]any
			_ = json.Unmarshal(rawIn, &s)
			props, _ := s["properties"].(map[string]any)
			if props == nil {
				props = map[string]any{}
			}
			props[IdempotencyKey] = map[string]any{
				"type": "string", "minLength": 1, "maxLength": pipeline.MaxIdempotencyKeyLen,
				"description": "Any string unique to this request. Retrying after a timeout with the SAME key and arguments returns " +
					"the original outcome and does nothing twice. Use a new key only for a new request.",
			}
			props[Revises] = map[string]any{
				"type": "string", "format": "uuid",
				"description": "Only when this call proposes again what a person sent back for changes: the action_id of your " +
					"proposal that ended in changes_requested, whose result.decision.reason said what to change. Leave it out otherwise.",
			}
			s["properties"] = props
			req, _ := s["required"].([]any)
			s["required"] = append(req, IdempotencyKey)
			b, _ := json.Marshal(s)
			in = json.RawMessage(b)
		}
		var outSchemaRaw json.RawMessage
		if withOutputSchema {
			rawResult, _ := json.Marshal(t.OutputSchema)
			outSchema, _ := json.Marshal(map[string]any{
				"type":     "object",
				"required": []string{"status"},
				"properties": map[string]any{
					"status": map[string]any{"type": "string", "enum": []string{"executed", "proposed", "denied", "failed", "rejected", "changes_requested", "cancelled", "error"},
						"description": "executed: done. proposed: queued for a person's confirmation, not done. denied, failed: not done. rejected, changes_requested, cancelled: a proposal replayed after it was decided so; not done. error: the call was never attempted."},
					"action_id":    map[string]any{"type": "string", "format": "uuid", "description": "the recorded action; absent for reads"},
					"review_state": map[string]any{"type": "string"},
					"replayed":     map[string]any{"type": "boolean", "description": "true when this is the stored outcome of an earlier call with the same idempotency_key"},
					"note":         map[string]any{"type": "string", "description": "what to do next, when that is not obvious"},
					"result":       json.RawMessage(rawResult),
					"error": map[string]any{"type": "object", "properties": map[string]any{
						"code": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}, "details": map[string]any{"type": "object"}}},
				},
			})
			outSchemaRaw = outSchema
		}
		closed := false
		out = append(out, &mcp.Tool{
			Name:         ToolName(t.Name),
			Description:  t.Description,
			InputSchema:  in,
			OutputSchema: outSchemaRaw,
			Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:   t.Kind == tool.Read,
				IdempotentHint: t.Kind != tool.Ephemeral,
				OpenWorldHint:  &closed,
			},
		})
	}
	return out
}

func TestMCPToolsListTokenBudget(t *testing.T) {
	c, srv, _ := newFilterServer(t, 1, true)
	cat := buildMCPCatalogue(c.P.Registry())

	if len(cat.ordered) < 50 || len(cat.ordered) > 70 {
		t.Fatalf("consolidated catalogue size %d outside target 50..70", len(cat.ordered))
	}

	legacyNoOut := legacyToolsSnapshot(c.P.Registry(), false)
	legacyWithOut := legacyToolsSnapshot(c.P.Registry(), true)

	allWire := make([]*mcp.Tool, len(cat.ordered))
	type llmTool struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema any    `json:"inputSchema"`
	}
	allLLM := make([]llmTool, len(cat.ordered))
	for i, rt := range cat.ordered {
		allWire[i] = rt.Full
		if tl := rt.Full; tl.OutputSchema != nil {
			t.Errorf("%s has non-nil OutputSchema", tl.Name)
		}
		allLLM[i] = llmTool{Name: rt.Full.Name, Description: rt.Full.Description, InputSchema: rt.Full.InputSchema}
	}

	measure := func(label string, v any, count int) (int, int, float64) {
		b, _ := json.Marshal(v)
		bpe := approxBPETokens(b)
		bytes4 := (len(b) + 3) / 4
		avgBPE := 0.0
		if count > 0 {
			avgBPE = float64(bpe) / float64(count)
		}
		t.Logf("%-28s tools=%3d  bytes=%6d  bpe_tokens=%6d (avg=%.1f/tool)  bytes/4=%6d",
			label, count, len(b), bpe, avgBPE, bytes4)
		return len(b), bpe, avgBPE
	}

	t.Logf("MCP tools/list quantitative comparison:")
	legNoOutBytes, legNoOutBPE, _ := measure("before_legacy_no_out_181", legacyNoOut, len(legacyNoOut))
	legFullBytes, legFullBPE, _ := measure("before_legacy_with_out_181", legacyWithOut, len(legacyWithOut))
	fullLLMBytes, fullLLMBPE, _ := measure("after_full_llm_68", allLLM, len(allLLM))
	fullWireBytes, fullWireBPE, _ := measure("after_full_wire_68", allWire, len(allWire))

	rootList, _ := listMCPTools(t, srv, tokenForActor(t, c, c.Root))
	measure("after_root_human", rootList, len(rootList))

	graderList, _ := listMCPTools(t, srv, tokenForActor(t, c, c.Grader))
	measure("after_grader_agent", graderList, len(graderList))

	tutor := c.OwnedRuntimeAgent(c.Sato, "Tutor")
	tutorSeat := c.Delegate(c.Course, tutor, c.SatoM, "course_tutor")
	denyAllCoursePerms(c, tutorSeat)
	c.Exec(`UPDATE course_member SET perm_document_read = 'autonomous', perm_submission_read = 'autonomous', perm_conversation_answer = 'autonomous' WHERE id = $1`, tutorSeat)
	_, tutorToken := c.HostToken(tutor)
	tutorList, _ := listMCPTools(t, srv, tutorToken)
	tutorBytes, _, _ := measure("after_course_tutor_agent", tutorList, len(tutorList))

	readOnlyTok := oauthTokenForAgent(t, c, srv, c.Grader, "mcp.read")
	readOnlyList, _ := listMCPTools(t, srv, readOnlyTok)
	measure("after_grader_oauth_read", readOnlyList, len(readOnlyList))

	unseated := c.Actor("agent", "unseated-budget")
	unseatedList, _ := listMCPTools(t, srv, tokenForActor(t, c, unseated))
	measure("after_unseated_agent", unseatedList, len(unseatedList))

	t.Logf("Reduction vs legacy (no outputSchema): BPE %d -> %d (-%.1f%%), bytes %d -> %d (-%.1f%%)",
		legNoOutBPE, fullWireBPE, 100.0*float64(legNoOutBPE-fullWireBPE)/float64(legNoOutBPE),
		legNoOutBytes, fullWireBytes, 100.0*float64(legNoOutBytes-fullWireBytes)/float64(legNoOutBytes))
	t.Logf("Reduction vs legacy (with outputSchema): BPE %d -> %d (-%.1f%%), bytes %d -> %d (-%.1f%%), LLM %dB",
		legFullBPE, fullWireBPE, 100.0*float64(legFullBPE-fullWireBPE)/float64(legFullBPE),
		legFullBytes, fullWireBytes, 100.0*float64(legFullBytes-fullWireBytes)/float64(legFullBytes), fullLLMBytes)
	_ = fullLLMBPE

	if fullWireBytes >= legFullBytes/10 {
		t.Fatalf("expected >90%% byte reduction vs legacy with OutputSchema (%d -> %d)", legFullBytes, fullWireBytes)
	}
	if fullWireBytes >= legNoOutBytes/6 {
		t.Fatalf("expected >83%% byte reduction vs legacy without OutputSchema (%d -> %d)", legNoOutBytes, fullWireBytes)
	}
	avgLLMBytes4 := float64((fullLLMBytes+3)/4) / float64(len(allLLM))
	if avgLLMBytes4 > 135.0 {
		t.Fatalf("average bytes/4 tokens per consolidated LLM tool %.1f exceeds 135", avgLLMBytes4)
	}
	if tutorTokens := (tutorBytes + 3) / 4; tutorTokens > 3500 {
		t.Fatalf("course_tutor tools/list estimated tokens %d exceeds 3500", tutorTokens)
	}
}
