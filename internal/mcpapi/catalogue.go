package mcpapi

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AIShie-Education/AIShie-Core/internal/tool"
)

type subOpSpec struct {
	Key          string
	RegistryName string
	Summary      string
}

type mcpToolSpec struct {
	Name          string
	Description   string
	DispatchField string
	Ops           []subOpSpec
}

type resolvedSubOp struct {
	Key     string
	Summary string
	Tool    tool.Tool
	Props   map[string]bool
}

type resolvedTool struct {
	Name          string
	Description   string
	DispatchField string
	Kind          tool.Kind
	Ops           []resolvedSubOp
	ByKey         map[string]resolvedSubOp
	AllProps      map[string]bool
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
			AllProps:      make(map[string]bool),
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
			props := extractSchemaProps(t.InputSchema)
			for p := range props {
				rt.AllProps[p] = true
			}
			ro := resolvedSubOp{Key: op.Key, Summary: op.Summary, Tool: t, Props: props}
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

func extractSchemaProps(schema any) map[string]bool {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil
	}
	var s struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil
	}
	props := make(map[string]bool, len(s.Properties))
	for k := range s.Properties {
		props[k] = true
	}
	return props
}

var destructiveOps = map[string]bool{
	"credential.revoke":         true,
	"agent.withdraw":            true,
	"agent.revoke_credential":   true,
	"oauth_client.rotate":       true,
	"oauth_client.revoke":       true,
	"actor.suspend":             true,
	"actor.revoke_credential":   true,
	"service.revoke_credential": true,
	"sso.delete":                true,
	"department.remove_admin":   true,
	"course.archive":            true,
	"course.join_link_revoke":   true,
	"member.remove":             true,
	"member.reset_password":     true,
	"assignment.delete":         true,
	"group.set_members":         true,
	"document.archive":          true,
	"document.purge":            true,
	"grade.regrade":             true,
	"grade.override_total":      true,
	"grade.clear_override":      true,
	"action.withdraw":           true,
	"conversation.retract":      true,
	"memory.forget":             true,
}

func buildDynamicDescription(rt *resolvedTool, ops []resolvedSubOp) string {
	if len(ops) == len(rt.Ops) || len(ops) == 0 {
		return rt.Description
	}
	phrases := make([]string, 0, len(ops))
	for _, op := range ops {
		if op.Summary != "" {
			phrases = append(phrases, op.Summary)
		}
	}
	if len(phrases) == 0 {
		return rt.Description
	}
	var joined string
	switch len(phrases) {
	case 1:
		joined = phrases[0]
	case 2:
		joined = phrases[0] + " or " + phrases[1]
	default:
		joined = strings.Join(phrases[:len(phrases)-1], ", ") + ", or " + phrases[len(phrases)-1]
	}
	runes := []rune(joined)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes) + "."
}

func buildMCPTool(rt *resolvedTool, ops []resolvedSubOp) *mcp.Tool {
	closed := false
	destructive := rt.Kind == tool.Write && slices.ContainsFunc(ops, func(op resolvedSubOp) bool {
		return destructiveOps[op.Tool.Name]
	})
	return &mcp.Tool{
		Name:        rt.Name,
		Description: buildDynamicDescription(rt, ops),
		InputSchema: buildInputSchema(rt.Kind, rt.DispatchField, ops),
		// Omit OutputSchema from tools/list to keep token footprint small.
		OutputSchema: nil,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    rt.Kind == tool.Read,
			DestructiveHint: &destructive,
			IdempotentHint:  rt.Kind != tool.Ephemeral,
			OpenWorldHint:   &closed,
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
			{Key: "profile", RegistryName: "me.get", Summary: "read your actor profile"},
			{Key: "memberships", RegistryName: "me.memberships", Summary: "read your course memberships"},
			{Key: "conversations", RegistryName: "me.conversations", Summary: "read your conversations"},
			{Key: "credentials", RegistryName: "credential.list", Summary: "list your active credentials"},
		},
	},
	{
		Name:          "credential_manage",
		Description:   "Issue an agent API token, change your password, or revoke a credential.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "issue_token", RegistryName: "credential.issue_token", Summary: "issue an agent API token"},
			{Key: "set_password", RegistryName: "credential.set_password", Summary: "change your password"},
			{Key: "revoke", RegistryName: "credential.revoke", Summary: "revoke a credential"},
		},
	},
	{
		Name:          "agent_read",
		Description:   "List your owned agents, inspect one agent, or list its credentials.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "agent.list", Summary: "list your owned agents"},
			{Key: "get", RegistryName: "agent.get", Summary: "inspect an owned agent"},
			{Key: "credentials", RegistryName: "agent.list_credentials", Summary: "list an agent's credentials"},
		},
	},
	{
		Name:          "agent_manage",
		Description:   "Create, update, suspend, reactivate, withdraw, or manage tokens for your owned agents.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "agent.create", Summary: "create an owned agent"},
			{Key: "update", RegistryName: "agent.update", Summary: "update an owned agent"},
			{Key: "suspend", RegistryName: "agent.suspend", Summary: "suspend an owned agent"},
			{Key: "reactivate", RegistryName: "agent.reactivate", Summary: "reactivate an owned agent"},
			{Key: "withdraw", RegistryName: "agent.withdraw", Summary: "withdraw an owned agent"},
			{Key: "issue_token", RegistryName: "agent.issue_token", Summary: "issue an agent token"},
			{Key: "revoke_credential", RegistryName: "agent.revoke_credential", Summary: "revoke an agent credential"},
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
			{Key: "create", RegistryName: "oauth_client.create", Summary: "create an OAuth client for an agent"},
			{Key: "rotate", RegistryName: "oauth_client.rotate", Summary: "rotate an OAuth client secret"},
			{Key: "revoke", RegistryName: "oauth_client.revoke", Summary: "revoke an OAuth client or grant"},
		},
	},

	// 2. Platform governance, terms, presets, service credentials, SSO, transcription & departments
	{
		Name:          "actor_read",
		Description:   "Read, list, lookup, or inspect credentials of platform actors.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "get", RegistryName: "actor.get", Summary: "read a platform actor"},
			{Key: "list", RegistryName: "actor.list", Summary: "list platform actors"},
			{Key: "credentials", RegistryName: "actor.list_credentials", Summary: "inspect actor credentials"},
			{Key: "lookup", RegistryName: "actor.lookup_by_email", Summary: "lookup an actor by email"},
		},
	},
	{
		Name:          "actor_manage",
		Description:   "Register, update, suspend, or reactivate a platform actor account.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "register", RegistryName: "actor.register", Summary: "register a platform actor"},
			{Key: "update", RegistryName: "actor.update", Summary: "update a platform actor"},
			{Key: "suspend", RegistryName: "actor.suspend", Summary: "suspend a platform actor"},
			{Key: "reactivate", RegistryName: "actor.reactivate", Summary: "reactivate a platform actor"},
		},
	},
	{
		Name:          "actor_credential_manage",
		Description:   "Issue tokens, revoke credentials, link SSO, or invite platform actors.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "issue_token", RegistryName: "actor.issue_token", Summary: "issue an actor token"},
			{Key: "revoke", RegistryName: "actor.revoke_credential", Summary: "revoke an actor credential"},
			{Key: "link_sso", RegistryName: "actor.link_sso", Summary: "link SSO to an actor"},
			{Key: "invite", RegistryName: "actor.invite", Summary: "invite an existing actor"},
			{Key: "invite_new", RegistryName: "actor.invite_new", Summary: "invite a new actor"},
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
			{Key: "create", RegistryName: "preset.create", Summary: "create a permission preset"},
			{Key: "update", RegistryName: "preset.update", Summary: "update a permission preset"},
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
			{Key: "issue", RegistryName: "service.issue_credential", Summary: "issue a service credential"},
			{Key: "revoke", RegistryName: "service.revoke_credential", Summary: "revoke a service credential"},
		},
	},
	{
		Name:          "sso_read",
		Description:   "List, read, or test single sign-on identity providers.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "sso.list", Summary: "list SSO identity providers"},
			{Key: "get", RegistryName: "sso.get", Summary: "read an SSO provider"},
			{Key: "test", RegistryName: "sso.test", Summary: "test an SSO provider"},
		},
	},
	{
		Name:          "sso_manage",
		Description:   "Create, update, enable, disable, or delete an SSO identity provider.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "sso.create", Summary: "create an SSO provider"},
			{Key: "update", RegistryName: "sso.update", Summary: "update an SSO provider"},
			{Key: "set_enabled", RegistryName: "sso.set_enabled", Summary: "enable or disable an SSO provider"},
			{Key: "delete", RegistryName: "sso.delete", Summary: "delete an SSO provider"},
		},
	},
	{
		Name:          "transcription_admin_read",
		Description:   "Read document transcription settings or list transcription jobs.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "settings", RegistryName: "document_text.admin_settings", Summary: "read document transcription settings"},
			{Key: "jobs", RegistryName: "document_text.admin_jobs", Summary: "list document transcription jobs"},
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
			{Key: "list", RegistryName: "department.list", Summary: "list departments"},
			{Key: "tree", RegistryName: "department.list_tree", Summary: "read the department tree"},
			{Key: "admins", RegistryName: "department.list_admins", Summary: "list department administrators"},
		},
	},
	{
		Name:          "department_manage",
		Description:   "Create, rename, move departments, or manage department administrators.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "department.create", Summary: "create a department"},
			{Key: "update", RegistryName: "department.update", Summary: "rename a department"},
			{Key: "move", RegistryName: "department.move", Summary: "move a department"},
			{Key: "add_admin", RegistryName: "department.add_admin", Summary: "add a department administrator"},
			{Key: "remove_admin", RegistryName: "department.remove_admin", Summary: "remove a department administrator"},
		},
	},

	// 3. Courses, join links, members & delegate seats
	{
		Name:          "course_read",
		Description:   "Read a course's details or list courses for administration.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "get", RegistryName: "course.get", Summary: "read a course's details"},
			{Key: "list", RegistryName: "course.list", Summary: "list courses for administration"},
		},
	},
	{
		Name:          "course_admin_manage",
		Description:   "Create, update, activate, archive, move a course, or seat an instructor.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "course.create", Summary: "create a course"},
			{Key: "update", RegistryName: "course.update", Summary: "update a course"},
			{Key: "activate", RegistryName: "course.activate", Summary: "activate a course"},
			{Key: "archive", RegistryName: "course.archive", Summary: "archive a course"},
			{Key: "move", RegistryName: "course.move", Summary: "move a course"},
			{Key: "seat_instructor", RegistryName: "course.seat_instructor", Summary: "seat a course instructor"},
		},
	},
	{
		Name:        "course_update_details",
		Description: "Update a course's title or description from your seat.",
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
			{Key: "create", RegistryName: "course.join_link_create", Summary: "create a course invite link"},
			{Key: "revoke", RegistryName: "course.join_link_revoke", Summary: "revoke a course invite link"},
		},
	},
	{
		Name:          "member_read",
		Description:   "List course members, read one seat, lookup an actor, or inspect delegate defaults.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "member.list", Summary: "list course members"},
			{Key: "get", RegistryName: "member.get", Summary: "read one course seat"},
			{Key: "lookup_actor", RegistryName: "member.lookup_actor", Summary: "lookup a course actor"},
			{Key: "delegate_defaults", RegistryName: "member.delegate_defaults", Summary: "inspect delegate defaults"},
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
			{Key: "add", RegistryName: "member.add", Summary: "add a course member"},
			{Key: "pause", RegistryName: "member.pause", Summary: "pause a member"},
			{Key: "resume", RegistryName: "member.resume", Summary: "resume a member"},
			{Key: "remove", RegistryName: "member.remove", Summary: "remove a member"},
			{Key: "set_role", RegistryName: "member.set_role", Summary: "set a member's role"},
			{Key: "update_perms", RegistryName: "member.update_perms", Summary: "update member permissions"},
			{Key: "update_perms_bulk", RegistryName: "member.update_perms_bulk", Summary: "bulk update member permissions"},
			{Key: "rescope", RegistryName: "member.rescope", Summary: "rescope a member"},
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
			{Key: "create", RegistryName: "component.create", Summary: "create a grading component"},
			{Key: "update", RegistryName: "component.update", Summary: "update a grading component"},
			{Key: "move", RegistryName: "component.move", Summary: "move a grading component"},
		},
	},
	{
		Name:          "assignment_read",
		Description:   "List assignments, read one assignment, or preview what deleting it removes.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "assignment.list", Summary: "list course assignments"},
			{Key: "get", RegistryName: "assignment.get", Summary: "read one assignment"},
			{Key: "delete_preview", RegistryName: "assignment.delete_preview", Summary: "preview assignment deletion"},
		},
	},
	{
		Name:          "assignment_write",
		Description:   "Create, update, publish, unpublish, or delete a course assignment.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "assignment.create", Summary: "create an assignment"},
			{Key: "update", RegistryName: "assignment.update", Summary: "update an assignment"},
			{Key: "publish", RegistryName: "assignment.publish", Summary: "publish an assignment"},
			{Key: "unpublish", RegistryName: "assignment.unpublish", Summary: "unpublish an assignment"},
			{Key: "delete", RegistryName: "assignment.delete", Summary: "delete an assignment"},
		},
	},
	{
		Name:          "group_read",
		Description:   "List course group sets or read one group set and its groups.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "group_set.list", Summary: "list course group sets"},
			{Key: "get", RegistryName: "group_set.get", Summary: "read a group set and its groups"},
		},
	},
	{
		Name:          "group_manage",
		Description:   "Create or update group sets and groups, assign members, or split students.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create_set", RegistryName: "group_set.create", Summary: "create a group set"},
			{Key: "update_set", RegistryName: "group_set.update", Summary: "update a group set"},
			{Key: "create_group", RegistryName: "group.create", Summary: "create groups"},
			{Key: "update_group", RegistryName: "group.update", Summary: "update a group"},
			{Key: "set_members", RegistryName: "group.set_members", Summary: "assign group members"},
			{Key: "split", RegistryName: "group.split", Summary: "split students into groups"},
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
			{Key: "list", RegistryName: "submission.list", Summary: "list submissions"},
			{Key: "get", RegistryName: "submission.get", Summary: "read one submission"},
			{Key: "roster", RegistryName: "submission.roster", Summary: "check submission roster status"},
		},
	},
	{
		Name:          "submission_write",
		Description:   "Start a submission, update its draft text, or hand it in.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "create", RegistryName: "submission.create", Summary: "start a submission"},
			{Key: "update_draft", RegistryName: "submission.update_draft", Summary: "update submission draft text"},
			{Key: "submit", RegistryName: "submission.submit", Summary: "hand in a submission"},
		},
	},
	{
		Name:          "submission_manage",
		Description:   "Update submission lateness, record missing work, or adjust group members.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "set_lateness", RegistryName: "submission.set_lateness", Summary: "update submission lateness"},
			{Key: "record_missing", RegistryName: "submission.record_missing", Summary: "record missing work"},
			{Key: "set_members", RegistryName: "submission.set_members", Summary: "adjust submission group members"},
		},
	},
	{
		Name:          "document_read",
		Description:   "List documents or read a document, its versions, file URL, or text.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "list", RegistryName: "document.list", Summary: "list documents"},
			{Key: "get", RegistryName: "document.get", Summary: "read a document"},
			{Key: "versions", RegistryName: "document.versions", Summary: "list document versions"},
			{Key: "file", RegistryName: "document.file", Summary: "get a file download URL"},
			{Key: "text", RegistryName: "document.text", Summary: "read file text"},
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
			{Key: "create", RegistryName: "document.create", Summary: "create a document"},
			{Key: "add_version", RegistryName: "document.add_version", Summary: "add a document version"},
			{Key: "publish", RegistryName: "document.publish", Summary: "publish a document version"},
			{Key: "update", RegistryName: "document.update", Summary: "update document metadata"},
			{Key: "archive", RegistryName: "document.archive", Summary: "archive a document"},
			{Key: "unarchive", RegistryName: "document.unarchive", Summary: "unarchive a document"},
			{Key: "text_update", RegistryName: "document.text_update", Summary: "update file text"},
			{Key: "text_retranscribe", RegistryName: "document.text_retranscribe", Summary: "retranscribe a file"},
			{Key: "rendition_retry", RegistryName: "document.rendition_retry", Summary: "retry file rendition"},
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
			{Key: "list", RegistryName: "grade.list", Summary: "list grades"},
			{Key: "get", RegistryName: "grade.get", Summary: "read one grade"},
			{Key: "gradebook", RegistryName: "gradebook.get", Summary: "read a student's gradebook"},
		},
	},
	{
		Name:          "grade_write",
		Description:   "Enter a draft grade, regrade a posted grade, or adjust a member score.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "submit", RegistryName: "grade.submit", Summary: "enter a draft grade"},
			{Key: "regrade", RegistryName: "grade.regrade", Summary: "regrade a posted grade"},
			{Key: "adjust", RegistryName: "grade.adjust", Summary: "adjust a member score"},
		},
	},
	{
		Name:          "grade_release",
		Description:   "Post draft grades, undo ungraded-as-zero marks, or apply peer evaluation results.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "post", RegistryName: "grade.post", Summary: "post draft grades"},
			{Key: "undo_ungraded_as_zero", RegistryName: "grade.undo_ungraded_as_zero", Summary: "undo ungraded-as-zero marks"},
			{Key: "apply_peer", RegistryName: "grade.apply_peer", Summary: "apply peer evaluation results"},
		},
	},
	{
		Name:          "grade_total_manage",
		Description:   "Override a student component total, clear an override, or comment on totals.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "override", RegistryName: "grade.override_total", Summary: "override a component total"},
			{Key: "clear_override", RegistryName: "grade.clear_override", Summary: "clear a total override"},
			{Key: "comment", RegistryName: "grade.comment_total", Summary: "comment on a component total"},
		},
	},
	{
		Name:          "peer_read",
		Description:   "Read a group assignment peer evaluation form or aggregated peer results.",
		DispatchField: "view",
		Ops: []subOpSpec{
			{Key: "form", RegistryName: "peer_form.get", Summary: "read a peer evaluation form"},
			{Key: "results", RegistryName: "peer_review.results", Summary: "read aggregated peer results"},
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
			{Key: "mine", RegistryName: "action.list_mine", Summary: "list your own actions"},
			{Key: "proposed", RegistryName: "action.list_proposed", Summary: "list pending proposals to decide"},
			{Key: "pending_review", RegistryName: "action.list_pending_review", Summary: "list actions awaiting review"},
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
			{Key: "decide", RegistryName: "action.decide", Summary: "decide a proposal"},
			{Key: "review", RegistryName: "action.review", Summary: "review an action"},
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
			{Key: "list", RegistryName: "conversation.list", Summary: "list conversations"},
			{Key: "get", RegistryName: "conversation.get", Summary: "read a conversation"},
			{Key: "messages", RegistryName: "conversation.messages", Summary: "read conversation messages"},
			{Key: "attachment", RegistryName: "conversation.attachment", Summary: "get an attachment download URL"},
			{Key: "respondents", RegistryName: "conversation.respondents", Summary: "list conversation respondents"},
			{Key: "upload_url", RegistryName: "conversation.upload_url", Summary: "get an attachment upload URL"},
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
			{Key: "open", RegistryName: "conversation.open", Summary: "open a new conversation with an agent"},
			{Key: "ask", RegistryName: "conversation.ask", Summary: "send a follow-up question"},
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
			{Key: "close", RegistryName: "conversation.close", Summary: "close a conversation"},
			{Key: "retract", RegistryName: "conversation.retract", Summary: "retract a message"},
			{Key: "mark_read", RegistryName: "conversation.mark_read", Summary: "mark a conversation read"},
			{Key: "rendition_retry", RegistryName: "conversation.rendition_retry", Summary: "retry attachment rendition"},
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
			{Key: "search", RegistryName: "memory.search", Summary: "search agent memory"},
			{Key: "list", RegistryName: "memory.list", Summary: "list agent memory entries"},
			{Key: "get", RegistryName: "memory.get", Summary: "read an agent memory entry"},
		},
	},
	{
		Name:          "memory_write",
		Description:   "Create, update, or delete an agent memory entry.",
		DispatchField: "action",
		Ops: []subOpSpec{
			{Key: "write", RegistryName: "memory.write", Summary: "create an agent memory entry"},
			{Key: "update", RegistryName: "memory.update", Summary: "update an agent memory entry"},
			{Key: "forget", RegistryName: "memory.forget", Summary: "delete an agent memory entry"},
		},
	},
	{
		Name:        "event_list",
		Description: "Poll course events starting after a sequence number.",
		Ops:         []subOpSpec{{RegistryName: "event.list"}},
	},
}
