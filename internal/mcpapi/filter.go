package mcpapi

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AIShie-Education/AIShie-Core/internal/authz"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/oauth"
	"github.com/AIShie-Education/AIShie-Core/internal/tool"
)

type permissionSnapshot struct {
	actor             domain.Actor
	actorKind         string
	hasOAuthScopes    bool
	scopes            []string
	liveSeats         []*domain.Member
	ownsAgentInCourse map[uuid.UUID]bool
}

var errPermissionCheck = errors.New("could not inspect caller permissions; retry")

// filterMiddleware intercepts tools/list and returns only tools whose declared
// permission conditions are not denied for the authenticated credential/actor.
// No semantic branching (such as role or course archived status) occurs here.
func filterMiddleware(d Deps, cat *mcpCatalogue) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/list" {
				return next(ctx, method, req)
			}
			if params, ok := req.GetParams().(*mcp.ListToolsParams); ok && params != nil && params.Cursor != "" {
				return &mcp.ListToolsResult{Tools: []*mcp.Tool{}}, nil
			}
			info := sdkauth.TokenInfoFromContext(ctx)
			if info == nil && req.GetExtra() != nil {
				info = req.GetExtra().TokenInfo
			}
			if info == nil {
				return nil, errors.New("no authenticated caller")
			}
			actorID, err := uuid.Parse(info.UserID)
			if err != nil {
				return nil, errors.New("no authenticated caller")
			}
			snap, err := loadPermissionSnapshot(ctx, d, info, actorID, time.Now())
			if err != nil {
				if ctx.Err() == nil {
					d.Log.Error("tools/list permission check failed", "actor_id", actorID, "err", err)
				}
				return nil, errPermissionCheck
			}
			tools := filterCatalogue(snap, cat, d.Memory)
			return &mcp.ListToolsResult{Tools: tools}, nil
		}
	}
}

func loadPermissionSnapshot(ctx context.Context, d Deps, info *sdkauth.TokenInfo, actorID uuid.UUID, now time.Time) (permissionSnapshot, error) {
	pool := d.Pipeline.Pool()
	q := dbq.New(pool)

	actor, err := authz.LoadActor(ctx, q, actorID)
	if err != nil {
		return permissionSnapshot{}, err
	}
	actorRow, err := q.GetActor(ctx, actorID)
	if err != nil {
		return permissionSnapshot{}, err
	}
	snap := permissionSnapshot{
		actor:             actor,
		actorKind:         actorRow.Kind,
		hasOAuthScopes:    info.Extra["oauth_token_id"] != nil,
		scopes:            info.Scopes,
		ownsAgentInCourse: map[uuid.UUID]bool{},
	}

	rows, err := q.ListMembershipsForActor(ctx, actorID)
	if err != nil {
		return permissionSnapshot{}, err
	}
	if len(rows) == 0 {
		return snap, nil
	}
	memberIDs := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		memberIDs[i] = r.MemberID
	}
	loaded, err := authz.LoadMembers(ctx, q, memberIDs)
	if err != nil {
		return permissionSnapshot{}, err
	}

	courseSeen := make(map[uuid.UUID]bool, len(loaded))
	courseIDs := make([]uuid.UUID, 0, len(loaded))
	for _, r := range rows {
		m, ok := loaded[r.MemberID]
		if !ok || !m.Live(now) || !m.PrincipalLive(now) {
			continue
		}
		snap.liveSeats = append(snap.liveSeats, m)
		if !courseSeen[m.CourseID] {
			courseSeen[m.CourseID] = true
			courseIDs = append(courseIDs, m.CourseID)
		}
	}

	if len(courseIDs) > 0 {
		qRows, err := pool.Query(ctx, `
			SELECT DISTINCT m.course_id
			FROM course_member m
			JOIN actor a ON a.id = m.actor_id
			WHERE m.course_id = ANY($1::uuid[]) AND a.owner_actor_id = $2`,
			courseIDs, actorID)
		if err != nil {
			return permissionSnapshot{}, err
		}
		defer qRows.Close()
		for qRows.Next() {
			var cid uuid.UUID
			if err := qRows.Scan(&cid); err != nil {
				return permissionSnapshot{}, err
			}
			snap.ownsAgentInCourse[cid] = true
		}
		if err := qRows.Err(); err != nil {
			return permissionSnapshot{}, err
		}
	}
	return snap, nil
}

func filterCatalogue(snap permissionSnapshot, cat *mcpCatalogue, memoryEnabled bool) []*mcp.Tool {
	tools := make([]*mcp.Tool, 0, len(cat.ordered))
	for _, rt := range cat.ordered {
		if !memoryEnabled && (rt.Name == "memory_read" || rt.Name == "memory_write") {
			continue
		}
		var allowed []resolvedSubOp
		for _, op := range rt.Ops {
			if mayExpose(snap, op.Tool) {
				allowed = append(allowed, op)
			}
		}
		switch len(allowed) {
		case 0:
			continue
		case len(rt.Ops):
			tools = append(tools, rt.Full)
		default:
			tools = append(tools, buildMCPTool(rt, allowed))
		}
	}
	return tools
}

func mayExpose(s permissionSnapshot, t tool.Tool) bool {
	if s.hasOAuthScopes {
		required := oauth.ScopeWrite
		if t.Kind == tool.Read {
			required = oauth.ScopeRead
		}
		if !oauth.HasScope(s.scopes, required) {
			return false
		}
	}
	if !s.actor.Active() {
		return false
	}
	if authz.Services(s.actor, "") != authz.ReasonNone {
		return false
	}
	if s.actor.PasswordChangeRequired && !t.SetsOwnPassword {
		return false
	}
	if t.Gate.CallerKind != "" && s.actorKind != t.Gate.CallerKind {
		return false
	}
	switch {
	case t.Gate.Self:
		return true
	case len(t.Gate.Platform) > 0:
		return authz.Platform(s.actor, t.Gate.Platform...).Level.Allowed()
	case t.Gate.Admin:
		_, dec := authz.Admin(s.actor, t.Kind != tool.Read)
		return dec.Level.Allowed()
	case t.Gate.CourseScoped():
		for _, m := range s.liveSeats {
			if seatAllows(s, m, t.Gate) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func seatAllows(s permissionSnapshot, m *domain.Member, g tool.Gate) bool {
	if len(g.Perms) > 0 {
		if g.Any {
			for _, p := range g.Perms {
				if m.Perm(p).Allowed() {
					return true
				}
			}
		} else {
			allAllowed := true
			for _, p := range g.Perms {
				if !m.Perm(p).Allowed() {
					allAllowed = false
					break
				}
			}
			if allAllowed {
				return true
			}
		}
	}
	return g.OwnAgents != nil && s.ownsAgentInCourse[m.CourseID]
}
