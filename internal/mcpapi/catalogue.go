package mcpapi

import (
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AIShie-Education/AIShie-Core/internal/tool"
)

type subOpSpec struct {
	Key          string
	RegistryName string
}

type mcpToolSpec struct {
	Name          string
	Description   string
	DispatchField string
	Ops           []subOpSpec
}

type resolvedSubOp struct {
	Key  string
	Tool tool.Tool
}

type resolvedTool struct {
	Name          string
	Description   string
	DispatchField string
	Kind          tool.Kind
	Ops           []resolvedSubOp
	ByKey         map[string]resolvedSubOp
	Full          *mcp.Tool
}

type mcpCatalogue struct {
	ordered []*resolvedTool
	byName  map[string]*resolvedTool
}

// LookupTool reports the underlying registry tools mapped to an MCP tool name.
func LookupTool(reg *tool.Registry, mcpName string) ([]string, bool) {
	cat := buildMCPCatalogue(reg)
	rt, ok := cat.byName[mcpName]
	if !ok {
		return nil, false
	}
	names := make([]string, len(rt.Ops))
	for i, op := range rt.Ops {
		names[i] = op.Tool.Name
	}
	return names, true
}

func buildMCPCatalogue(reg *tool.Registry) *mcpCatalogue {
	cat := &mcpCatalogue{
		ordered: make([]*resolvedTool, 0, len(mcpSpecs)),
		byName:  make(map[string]*resolvedTool, len(mcpSpecs)),
	}
	covered := make(map[string]string)

	for _, spec := range mcpSpecs {
		if spec.Name == "" || len(spec.Name) > 64 {
			panic(fmt.Sprintf("mcpapi: invalid MCP tool name %q", spec.Name))
		}
		if _, dup := cat.byName[spec.Name]; dup {
			panic(fmt.Sprintf("mcpapi: duplicate MCP tool %q", spec.Name))
		}
		if spec.Description == "" {
			panic(fmt.Sprintf("mcpapi: MCP tool %q has empty description", spec.Name))
		}
		if len(spec.Ops) == 0 {
			panic(fmt.Sprintf("mcpapi: MCP tool %q has no underlying operations", spec.Name))
		}
		if len(spec.Ops) > 1 && spec.DispatchField != "view" && spec.DispatchField != "action" {
			panic(fmt.Sprintf("mcpapi: merged MCP tool %q must dispatch via view or action, got %q", spec.Name, spec.DispatchField))
		}
		if len(spec.Ops) == 1 && spec.DispatchField != "" {
			panic(fmt.Sprintf("mcpapi: single-op MCP tool %q must not set dispatch field %q", spec.Name, spec.DispatchField))
		}

		rt := &resolvedTool{
			Name:          spec.Name,
			Description:   spec.Description,
			DispatchField: spec.DispatchField,
			Ops:           make([]resolvedSubOp, 0, len(spec.Ops)),
			ByKey:         make(map[string]resolvedSubOp, len(spec.Ops)),
		}
		for i, op := range spec.Ops {
			t, ok := reg.Get(op.RegistryName)
			if !ok {
				panic(fmt.Sprintf("mcpapi: %q references unknown registry tool %q", spec.Name, op.RegistryName))
			}
			if t.Internal || t.Unlisted || t.Gate.Service != "" {
				panic(fmt.Sprintf("mcpapi: %q references non-MCP registry tool %q", spec.Name, op.RegistryName))
			}
			if prev, dup := covered[t.Name]; dup {
				panic(fmt.Sprintf("mcpapi: registry tool %q mapped by both %q and %q", t.Name, prev, spec.Name))
			}
			covered[t.Name] = spec.Name

			if i == 0 {
				rt.Kind = t.Kind
			} else if t.Kind != rt.Kind {
				panic(fmt.Sprintf("mcpapi: %q mixes Kind (%v != %v on %q)", spec.Name, t.Kind, rt.Kind, t.Name))
			}
			if spec.DispatchField != "" {
				if op.Key == "" {
					panic(fmt.Sprintf("mcpapi: %q sub-op %q has empty key", spec.Name, op.RegistryName))
				}
				if _, dup := rt.ByKey[op.Key]; dup {
					panic(fmt.Sprintf("mcpapi: %q has duplicate key %q", spec.Name, op.Key))
				}
			}
			ro := resolvedSubOp{Key: op.Key, Tool: t}
			rt.Ops = append(rt.Ops, ro)
			if spec.DispatchField != "" {
				rt.ByKey[op.Key] = ro
			}
		}
		rt.Full = buildMCPTool(rt, rt.Ops)
		cat.ordered = append(cat.ordered, rt)
		cat.byName[rt.Name] = rt
	}

	for _, t := range reg.Exposed() {
		if t.Gate.Service != "" {
			continue
		}
		if _, ok := covered[t.Name]; !ok {
			panic(fmt.Sprintf("mcpapi: exposed registry tool %q is not mapped to any MCP tool", t.Name))
		}
	}
	return cat
}

func buildMCPTool(rt *resolvedTool, ops []resolvedSubOp) *mcp.Tool {
	return &mcp.Tool{
		Name:        rt.Name,
		Description: rt.Description,
		InputSchema: buildInputSchema(rt.Kind, rt.DispatchField, ops),
		// Omit OutputSchema from tools/list to keep token footprint small.
		OutputSchema: nil,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:   rt.Kind == tool.Read,
			IdempotentHint: rt.Kind != tool.Ephemeral,
		},
	}
}

func opKeys(ops []resolvedSubOp) string {
	keys := make([]string, len(ops))
	for i, op := range ops {
		keys[i] = op.Key
	}
	return strings.Join(keys, ", ")
}

var mcpSpecs = []mcpToolSpec{
	// 1. Account, credentials, owned agents & OAuth clients
	{
		Name:          "me_read",
		Description:   "Read your actor profile, course memberships, conversations, or active credentials.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "profile", RegistryName: "me.get"},
			{Key: "memberships", RegistryName: "me.memberships"},
			{Key: "conversations", RegistryName: "me.conversations"},
			{Key: "credentials", RegistryName: "credential.list"},
		},
	},
	{
		Name:          "credential_manage",
		Description:   "Issue an agent API token, change your password, or revoke a credential.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "issue_token", RegistryName: "credential.issue_token"},
			{Key: "set_password", RegistryName: "credential.set_password"},
			{Key: "revoke", RegistryName: "credential.revoke"},
		},
	},
	{
		Name:          "agent_read",
		Description:   "List your owned agents, inspect one agent, or list its credentials.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "agent.list"},
			{Key: "get", RegistryName: "agent.get"},
			{Key: "credentials", RegistryName: "agent.list_credentials"},
		},
	},
	{
		Name:          "agent_manage",
		Description:   "Create, update, suspend, reactivate, withdraw, or manage tokens for your owned agents.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "agent.create"},
			{Key: "update", RegistryName: "agent.update"},
			{Key: "suspend", RegistryName: "agent.suspend"},
			{Key: "reactivate", RegistryName: "agent.reactivate"},
			{Key: "withdraw", RegistryName: "agent.withdraw"},
			{Key: "issue_token", RegistryName: "agent.issue_token"},
			{Key: "revoke_credential", RegistryName: "agent.revoke_credential"},
		},
	},
	{
		Name:        "oauth_client_list",
		Description: "List OAuth clients registered for an agent actor.",
		Ops:         []subOpSpec{{RegistryName: "oauth_client.list"}},
	},
	{
		Name:          "oauth_client_manage",
		Description:   "Create, rotate secrets for, or revoke an OAuth client for an agent.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "oauth_client.create"},
			{Key: "rotate", RegistryName: "oauth_client.rotate"},
			{Key: "revoke", RegistryName: "oauth_client.revoke"},
		},
	},

	// 2. Platform governance, terms, presets, service credentials, SSO, transcription & departments
	{
		Name:          "actor_read",
		Description:   "Read, list, lookup, or inspect credentials of platform actors.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "get", RegistryName: "actor.get"},
			{Key: "list", RegistryName: "actor.list"},
			{Key: "credentials", RegistryName: "actor.list_credentials"},
			{Key: "lookup", RegistryName: "actor.lookup_by_email"},
		},
	},
	{
		Name:          "actor_manage",
		Description:   "Register, update, suspend, or reactivate a platform actor account.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "register", RegistryName: "actor.register"},
			{Key: "update", RegistryName: "actor.update"},
			{Key: "suspend", RegistryName: "actor.suspend"},
			{Key: "reactivate", RegistryName: "actor.reactivate"},
		},
	},
	{
		Name:          "actor_credential_manage",
		Description:   "Issue tokens, revoke credentials, link SSO, or invite platform actors.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "issue_token", RegistryName: "actor.issue_token"},
			{Key: "revoke", RegistryName: "actor.revoke_credential"},
			{Key: "link_sso", RegistryName: "actor.link_sso"},
			{Key: "invite", RegistryName: "actor.invite"},
			{Key: "invite_new", RegistryName: "actor.invite_new"},
		},
	},
	{
		Name:        "term_list",
		Description: "List all academic terms configured on the platform.",
		Ops:         []subOpSpec{{RegistryName: "term.list"}},
	},
	{
		Name:        "term_create",
		Description: "Create a new academic term on the platform.",
		Ops:         []subOpSpec{{RegistryName: "term.create"}},
	},
	{
		Name:        "preset_list",
		Description: "List available course permission presets on the platform.",
		Ops:         []subOpSpec{{RegistryName: "preset.list"}},
	},
	{
		Name:          "preset_write",
		Description:   "Create or update a custom course permission preset.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "preset.create"},
			{Key: "update", RegistryName: "preset.update"},
		},
	},
	{
		Name:        "service_credential_read",
		Description: "List credentials issued to platform site services.",
		Ops:         []subOpSpec{{RegistryName: "service.list_credentials"}},
	},
	{
		Name:          "service_credential_manage",
		Description:   "Issue or revoke a credential for a site service.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "issue", RegistryName: "service.issue_credential"},
			{Key: "revoke", RegistryName: "service.revoke_credential"},
		},
	},
	{
		Name:          "sso_read",
		Description:   "List, read, or test single sign-on identity providers.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "sso.list"},
			{Key: "get", RegistryName: "sso.get"},
			{Key: "test", RegistryName: "sso.test"},
		},
	},
	{
		Name:          "sso_manage",
		Description:   "Create, update, enable, disable, or delete an SSO identity provider.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "sso.create"},
			{Key: "update", RegistryName: "sso.update"},
			{Key: "set_enabled", RegistryName: "sso.set_enabled"},
			{Key: "delete", RegistryName: "sso.delete"},
		},
	},
	{
		Name:          "transcription_admin_read",
		Description:   "Read document transcription settings or list transcription jobs.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "settings", RegistryName: "document_text.admin_settings"},
			{Key: "jobs", RegistryName: "document_text.admin_jobs"},
		},
	},
	{
		Name:        "transcription_admin_update",
		Description: "Save platform document transcription settings and seal any updated API key.",
		Ops:         []subOpSpec{{RegistryName: "document_text.admin_update"}},
	},
	{
		Name:        "transcription_admin_test",
		Description: "Probe transcription provider credentials and model reachability without saving.",
		Ops:         []subOpSpec{{RegistryName: "document_text.admin_test"}},
	},
	{
		Name:          "department_read",
		Description:   "List departments, read the department tree, or list department administrators.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "department.list"},
			{Key: "tree", RegistryName: "department.list_tree"},
			{Key: "admins", RegistryName: "department.list_admins"},
		},
	},
	{
		Name:          "department_manage",
		Description:   "Create, rename, move departments, or manage department administrators.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "department.create"},
			{Key: "update", RegistryName: "department.update"},
			{Key: "move", RegistryName: "department.move"},
			{Key: "add_admin", RegistryName: "department.add_admin"},
			{Key: "remove_admin", RegistryName: "department.remove_admin"},
		},
	},

	// 3. Courses, join links, members & delegate seats
	{
		Name:          "course_read",
		Description:   "Read a course's details or list courses for administration.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "get", RegistryName: "course.get"},
			{Key: "list", RegistryName: "course.list"},
		},
	},
	{
		Name:          "course_admin_manage",
		Description:   "Create, update, activate, archive, move a course, or seat an instructor.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "course.create"},
			{Key: "update", RegistryName: "course.update"},
			{Key: "activate", RegistryName: "course.activate"},
			{Key: "archive", RegistryName: "course.archive"},
			{Key: "move", RegistryName: "course.move"},
			{Key: "seat_instructor", RegistryName: "course.seat_instructor"},
		},
	},
	{
		Name:        "course_update_details",
		Description: "Update a course's title, description, or time zone from your seat.",
		Ops:         []subOpSpec{{RegistryName: "course.update_details"}},
	},
	{
		Name:        "join_link_list",
		Description: "List invite join links created for a course.",
		Ops:         []subOpSpec{{RegistryName: "course.join_link_list"}},
	},
	{
		Name:          "join_link_manage",
		Description:   "Create a course invite link or revoke an existing one.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "course.join_link_create"},
			{Key: "revoke", RegistryName: "course.join_link_revoke"},
		},
	},
	{
		Name:          "member_read",
		Description:   "List course members, read one seat, lookup an actor, or inspect delegate defaults.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "member.list"},
			{Key: "get", RegistryName: "member.get"},
			{Key: "lookup_actor", RegistryName: "member.lookup_actor"},
			{Key: "delegate_defaults", RegistryName: "member.delegate_defaults"},
		},
	},
	{
		Name:        "member_add_delegate",
		Description: "Seat one of your owned agents as your delegate in a course.",
		Ops:         []subOpSpec{{RegistryName: "member.add_delegate"}},
	},
	{
		Name:          "member_manage",
		Description:   "Add, pause, resume, remove, or update roles, permissions, and scopes of members.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "add", RegistryName: "member.add"},
			{Key: "pause", RegistryName: "member.pause"},
			{Key: "resume", RegistryName: "member.resume"},
			{Key: "remove", RegistryName: "member.remove"},
			{Key: "set_role", RegistryName: "member.set_role"},
			{Key: "update_perms", RegistryName: "member.update_perms"},
			{Key: "update_perms_bulk", RegistryName: "member.update_perms_bulk"},
			{Key: "rescope", RegistryName: "member.rescope"},
		},
	},
	{
		Name:        "member_reset_password",
		Description: "Issue a one-time temporary password for a course member.",
		Ops:         []subOpSpec{{RegistryName: "member.reset_password"}},
	},

	// 4. Components, assignments, groups, submissions & documents
	{
		Name:        "component_tree",
		Description: "Read the grading component tree and weights of a course.",
		Ops:         []subOpSpec{{RegistryName: "component.tree"}},
	},
	{
		Name:          "component_write",
		Description:   "Create, update, or move a grading component in a course.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "component.create"},
			{Key: "update", RegistryName: "component.update"},
			{Key: "move", RegistryName: "component.move"},
		},
	},
	{
		Name:          "assignment_read",
		Description:   "List assignments, read one assignment, or preview what deleting it removes.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "assignment.list"},
			{Key: "get", RegistryName: "assignment.get"},
			{Key: "delete_preview", RegistryName: "assignment.delete_preview"},
		},
	},
	{
		Name:          "assignment_write",
		Description:   "Create, update, publish, unpublish, or delete a course assignment.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "assignment.create"},
			{Key: "update", RegistryName: "assignment.update"},
			{Key: "publish", RegistryName: "assignment.publish"},
			{Key: "unpublish", RegistryName: "assignment.unpublish"},
			{Key: "delete", RegistryName: "assignment.delete"},
		},
	},
	{
		Name:          "group_read",
		Description:   "List course group sets or read one group set and its groups.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "group_set.list"},
			{Key: "get", RegistryName: "group_set.get"},
		},
	},
	{
		Name:          "group_manage",
		Description:   "Create or update group sets and groups, assign members, or split students.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create_set", RegistryName: "group_set.create"},
			{Key: "update_set", RegistryName: "group_set.update"},
			{Key: "create_group", RegistryName: "group.create"},
			{Key: "update_group", RegistryName: "group.update"},
			{Key: "set_members", RegistryName: "group.set_members"},
			{Key: "split", RegistryName: "group.split"},
		},
	},
	{
		Name:        "group_sign_up",
		Description: "Sign up for, switch, or leave a student group in an open set.",
		Ops:         []subOpSpec{{RegistryName: "group.sign_up"}},
	},
	{
		Name:          "submission_read",
		Description:   "List submissions, read one submission, or check assignment submission roster status.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "submission.list"},
			{Key: "get", RegistryName: "submission.get"},
			{Key: "roster", RegistryName: "submission.roster"},
		},
	},
	{
		Name:          "submission_write",
		Description:   "Start a submission, update its draft text, or hand it in.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "submission.create"},
			{Key: "update_draft", RegistryName: "submission.update_draft"},
			{Key: "submit", RegistryName: "submission.submit"},
		},
	},
	{
		Name:          "submission_manage",
		Description:   "Update submission lateness, record missing work, or adjust group members.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "set_lateness", RegistryName: "submission.set_lateness"},
			{Key: "record_missing", RegistryName: "submission.record_missing"},
			{Key: "set_members", RegistryName: "submission.set_members"},
		},
	},
	{
		Name:          "document_read",
		Description:   "List documents or read a document, its versions, file URL, or text.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "document.list"},
			{Key: "get", RegistryName: "document.get"},
			{Key: "versions", RegistryName: "document.versions"},
			{Key: "file", RegistryName: "document.file"},
			{Key: "text", RegistryName: "document.text"},
		},
	},
	{
		Name:        "materials_search",
		Description: "Search readable course materials, instructions, and rubrics by keyword.",
		Ops:         []subOpSpec{{RegistryName: "course_materials.search"}},
	},
	{
		Name:        "document_upload_url",
		Description: "Get a presigned upload URL and token for attaching a document file.",
		Ops:         []subOpSpec{{RegistryName: "document.upload_url"}},
	},
	{
		Name:          "document_write",
		Description:   "Create, version, publish, update, archive documents, or manage transcriptions and renditions.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "document.create"},
			{Key: "add_version", RegistryName: "document.add_version"},
			{Key: "publish", RegistryName: "document.publish"},
			{Key: "update", RegistryName: "document.update"},
			{Key: "archive", RegistryName: "document.archive"},
			{Key: "unarchive", RegistryName: "document.unarchive"},
			{Key: "text_update", RegistryName: "document.text_update"},
			{Key: "text_retranscribe", RegistryName: "document.text_retranscribe"},
			{Key: "rendition_retry", RegistryName: "document.rendition_retry"},
		},
	},
	{
		Name:        "document_purge",
		Description: "Permanently purge a document or version and its stored files.",
		Ops:         []subOpSpec{{RegistryName: "document.purge"}},
	},

	// 5. Grades, peer evaluation, actions, conversations, memory & events
	{
		Name:          "grade_read",
		Description:   "List grades, read one grade, or read the course gradebook.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "grade.list"},
			{Key: "get", RegistryName: "grade.get"},
			{Key: "gradebook", RegistryName: "gradebook.get"},
		},
	},
	{
		Name:          "grade_write",
		Description:   "Enter a draft grade, regrade a posted grade, or adjust a member score.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "submit", RegistryName: "grade.submit"},
			{Key: "regrade", RegistryName: "grade.regrade"},
			{Key: "adjust", RegistryName: "grade.adjust"},
		},
	},
	{
		Name:          "grade_release",
		Description:   "Post draft grades, undo ungraded-as-zero marks, or apply peer evaluation results.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "post", RegistryName: "grade.post"},
			{Key: "undo_ungraded_as_zero", RegistryName: "grade.undo_ungraded_as_zero"},
			{Key: "apply_peer", RegistryName: "grade.apply_peer"},
		},
	},
	{
		Name:          "grade_total_manage",
		Description:   "Override a student component total, clear an override, or comment on totals.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "override", RegistryName: "grade.override_total"},
			{Key: "clear_override", RegistryName: "grade.clear_override"},
			{Key: "comment", RegistryName: "grade.comment_total"},
		},
	},
	{
		Name:          "peer_read",
		Description:   "Read a group assignment peer evaluation form or aggregated peer results.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "form", RegistryName: "peer_form.get"},
			{Key: "results", RegistryName: "peer_review.results"},
		},
	},
	{
		Name:        "peer_form_set",
		Description: "Configure or update the peer evaluation form for a group assignment.",
		Ops:         []subOpSpec{{RegistryName: "peer_form.set"}},
	},
	{
		Name:        "peer_review_submit",
		Description: "Submit your peer evaluation sheet for teammates on a group assignment.",
		Ops:         []subOpSpec{{RegistryName: "peer_review.submit"}},
	},
	{
		Name:          "action_list",
		Description:   "List your own actions, pending proposals to decide, or actions awaiting review.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "mine", RegistryName: "action.list_mine"},
			{Key: "proposed", RegistryName: "action.list_proposed"},
			{Key: "pending_review", RegistryName: "action.list_pending_review"},
		},
	},
	{
		Name:        "action_get",
		Description: "Read full details and payload of a proposed or reviewable action.",
		Ops:         []subOpSpec{{RegistryName: "action.get"}},
	},
	{
		Name:          "action_judge",
		Description:   "Approve, reject, or request changes on a proposal, or review an action.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "decide", RegistryName: "action.decide"},
			{Key: "review", RegistryName: "action.review"},
		},
	},
	{
		Name:        "action_withdraw",
		Description: "Withdraw an undecided proposal made by you or your agent.",
		Ops:         []subOpSpec{{RegistryName: "action.withdraw"}},
	},
	{
		Name:          "conversation_read",
		Description:   "Read conversations, messages, attachments, respondents, or get an attachment upload URL.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "conversation.list"},
			{Key: "get", RegistryName: "conversation.get"},
			{Key: "messages", RegistryName: "conversation.messages"},
			{Key: "attachment", RegistryName: "conversation.attachment"},
			{Key: "respondents", RegistryName: "conversation.respondents"},
			{Key: "upload_url", RegistryName: "conversation.upload_url"},
		},
	},
	{
		Name:        "conversation_inbox",
		Description: "List course conversations currently waiting for your answer.",
		Ops:         []subOpSpec{{RegistryName: "conversation.inbox"}},
	},
	{
		Name:          "conversation_ask",
		Description:   "Open a new conversation with an agent or send a follow-up question.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "open", RegistryName: "conversation.open"},
			{Key: "ask", RegistryName: "conversation.ask"},
		},
	},
	{
		Name:        "conversation_answer",
		Description: "Post an answer to a conversation message waiting for your reply.",
		Ops:         []subOpSpec{{RegistryName: "conversation.answer"}},
	},
	{
		Name:        "conversation_draft",
		Description: "Publish or clear an ephemeral in-progress answer draft and steps.",
		Ops:         []subOpSpec{{RegistryName: "conversation.draft"}},
	},
	{
		Name:          "conversation_manage",
		Description:   "Close a conversation, retract a message, mark read, or retry attachment rendition.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "close", RegistryName: "conversation.close"},
			{Key: "retract", RegistryName: "conversation.retract"},
			{Key: "mark_read", RegistryName: "conversation.mark_read"},
			{Key: "rendition_retry", RegistryName: "conversation.rendition_retry"},
		},
	},
	{
		Name:        "conversation_export",
		Description: "Export conversations for audit across a course, department, or platform.",
		Ops:         []subOpSpec{{RegistryName: "conversation.export"}},
	},
	{
		Name:        "conversation_export_file",
		Description: "Get download URLs for a completed conversation audit export.",
		Ops:         []subOpSpec{{RegistryName: "conversation.export_file"}},
	},
	{
		Name:          "memory_read",
		Description:   "Search, list, or read persistent agent memory entries.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "search", RegistryName: "memory.search"},
			{Key: "list", RegistryName: "memory.list"},
			{Key: "get", RegistryName: "memory.get"},
		},
	},
	{
		Name:          "memory_write",
		Description:   "Create, update, or delete an agent memory entry.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "write", RegistryName: "memory.write"},
			{Key: "update", RegistryName: "memory.update"},
			{Key: "forget", RegistryName: "memory.forget"},
		},
	},
	{
		Name:        "event_list",
		Description: "Poll course events starting after a sequence number.",
		Ops:         []subOpSpec{{RegistryName: "event.list"}},
	},
}
