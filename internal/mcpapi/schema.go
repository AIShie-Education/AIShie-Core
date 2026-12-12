package mcpapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/AIShie-Education/AIShie-Core/internal/tool"
)

// nonObviousDescriptions supplies concise hints only where a parameter name
// alone is ambiguous; self-explanatory parameters omit descriptions.
var nonObviousDescriptions = map[string]string{
	"wait_s":    "Long-poll seconds",
	"part":      "1-based chunk",
	"by":        "size or count",
	"n":         "Group size or count",
	"since_seq": "after sequence number",
}

func buildInputSchema(kind tool.Kind, dispatchField string, ops []resolvedSubOp) json.RawMessage {
	mergedProps := map[string]any{}
	var reqIntersection []string
	condReq := map[string][]string{}
	optInOp := map[string]bool{}

	for i, op := range ops {
		raw, err := json.Marshal(op.Tool.InputSchema)
		if err != nil {
			panic(fmt.Sprintf("mcpapi: %s: input schema: %v", op.Tool.Name, err))
		}
		var s map[string]any
		if err := json.Unmarshal(raw, &s); err != nil {
			panic(fmt.Sprintf("mcpapi: %s: input schema: %v", op.Tool.Name, err))
		}

		if p, _ := s["properties"].(map[string]any); p != nil {
			switch op.Tool.Name {
			case "grade.apply_peer":
				// Strip internal proposal-pin fields so models never send them.
				delete(p, "form_version")
				delete(p, "grades")
			case "assignment.delete":
				// Confirm echoes the opaque counts object returned by delete_preview.
				if _, has := p["confirm"]; has {
					p["confirm"] = map[string]any{"type": "object"}
				}
			}
		}

		var opReq []string
		for _, r := range toStringSlice(s["required"]) {
			if op.Tool.Name == "grade.apply_peer" && (r == "form_version" || r == "grades") {
				continue
			}
			opReq = append(opReq, r)
			if dispatchField != "" && op.Key != "" {
				condReq[r] = append(condReq[r], op.Key)
			}
		}
		if i == 0 {
			reqIntersection = opReq
		} else {
			reqIntersection = intersectStrings(reqIntersection, opReq)
		}

		props, _ := s["properties"].(map[string]any)
		for name, rawProp := range props {
			if !slices.Contains(opReq, name) {
				optInOp[name] = true
			}
			propMap, ok := rawProp.(map[string]any)
			if !ok {
				continue
			}
			compacted := compactPropSchema(name, propMap)
			if prev, exists := mergedProps[name]; exists {
				if prevMap, ok := prev.(map[string]any); ok {
					mergedProps[name] = mergePropSchemas(name, prevMap, compacted)
					continue
				}
			}
			mergedProps[name] = compacted
		}
	}

	var required []string
	if dispatchField != "" {
		enumVals := make([]string, len(ops))
		for i, op := range ops {
			enumVals[i] = op.Key
		}
		mergedProps[dispatchField] = map[string]any{
			"type": "string",
			"enum": enumVals,
		}
		required = append(required, dispatchField)
	}
	for _, r := range reqIntersection {
		if !slices.Contains(required, r) {
			required = append(required, r)
		}
	}
	if dispatchField != "" && len(ops) > 1 {
		for name, rawProp := range mergedProps {
			if slices.Contains(required, name) || !optInOp[name] {
				continue
			}
			forOps := condReq[name]
			if len(forOps) == 0 {
				continue
			}
			propMap, ok := rawProp.(map[string]any)
			if !ok {
				continue
			}
			reqHint := "req: " + strings.Join(forOps, ",")
			if existing, _ := propMap["description"].(string); existing != "" {
				propMap["description"] = existing + "; " + reqHint
			} else {
				propMap["description"] = reqHint
			}
		}
	}
	if kind == tool.Write {
		mergedProps[IdempotencyKey] = map[string]any{"type": "string"}
		mergedProps[Revises] = map[string]any{"type": "string"}
		if !slices.Contains(required, IdempotencyKey) {
			required = append(required, IdempotencyKey)
		}
	}

	root := map[string]any{
		"type":       "object",
		"properties": mergedProps,
	}
	if len(required) > 0 {
		root["required"] = required
	}
	out, err := json.Marshal(root)
	if err != nil {
		panic(fmt.Sprintf("mcpapi: marshal schema: %v", err))
	}
	return out
}

func compactPropSchema(fieldName string, in map[string]any) map[string]any {
	out := maps.Clone(in)
	delete(out, "description")
	if _, isBool := out["additionalProperties"].(bool); isBool {
		delete(out, "additionalProperties")
	} else if addl, ok := out["additionalProperties"].(map[string]any); ok {
		out["additionalProperties"] = compactPropSchema("", addl)
	}

	// Unwrap nullable JSON Schema unions (e.g. ["null", "string"] -> "string").
	if rawType, ok := out["type"]; ok {
		nonNull := stripNullType(rawType)
		if len(nonNull) == 1 {
			out["type"] = nonNull[0]
		} else if len(nonNull) > 1 {
			out["type"] = nonNull
		}
		// Compact decimal.Decimal schemas by removing the verbose regex pattern.
		if isNumberStringUnion(nonNull) {
			delete(out, "pattern")
		}
	}
	if f, _ := out["format"].(string); f == "uuid" || f == "date-time" {
		delete(out, "format")
	}
	if minVal, ok := toFloat64(out["minimum"]); ok && minVal <= -2147483648 {
		delete(out, "minimum")
	}
	if maxVal, ok := toFloat64(out["maximum"]); ok && maxVal >= 2147483647 {
		delete(out, "maximum")
	}

	if hint, ok := nonObviousDescriptions[fieldName]; ok {
		out["description"] = hint
	}

	if items, ok := out["items"].(map[string]any); ok {
		out["items"] = compactPropSchema("", items)
	}
	if subProps, ok := out["properties"].(map[string]any); ok {
		delete(out, "required")
		cleanSub := make(map[string]any, len(subProps))
		for k, v := range subProps {
			if vm, ok := v.(map[string]any); ok {
				cleanSub[k] = compactPropSchema(k, vm)
			} else {
				cleanSub[k] = v
			}
		}
		out["properties"] = cleanSub
	}
	return out
}

func mergePropSchemas(name string, a, b map[string]any) map[string]any {
	out := maps.Clone(a)
	if fmtA, _ := a["format"].(string); fmtA != "" {
		if fmtB, _ := b["format"].(string); fmtB != fmtA {
			delete(out, "format")
		}
	}
	// Widen lower/upper numeric bounds rather than tightening to one sub-op's limit.
	for _, key := range []string{"minimum", "minLength"} {
		va, okA := toFloat64(a[key])
		vb, okB := toFloat64(b[key])
		if okA && okB {
			if vb < va {
				out[key] = b[key]
			}
		} else {
			delete(out, key)
		}
	}
	for _, key := range []string{"maximum", "maxLength"} {
		va, okA := toFloat64(a[key])
		vb, okB := toFloat64(b[key])
		if okA && okB {
			if vb > va {
				out[key] = b[key]
			}
		} else {
			delete(out, key)
		}
	}
	if ea := toStringSlice(a["enum"]); len(ea) > 0 {
		if eb := toStringSlice(b["enum"]); len(eb) > 0 {
			union := slices.Clone(ea)
			for _, v := range eb {
				if !slices.Contains(union, v) {
					union = append(union, v)
				}
			}
			out["enum"] = union
		} else {
			delete(out, "enum")
		}
	}
	if pa, okA := a["properties"].(map[string]any); okA {
		if pb, okB := b["properties"].(map[string]any); okB {
			mergedSub := maps.Clone(pa)
			for k, rawB := range pb {
				vb, okMapB := rawB.(map[string]any)
				if rawA, exists := mergedSub[k]; exists && okMapB {
					if va, okMapA := rawA.(map[string]any); okMapA {
						mergedSub[k] = mergePropSchemas(k, va, vb)
						continue
					}
				}
				mergedSub[k] = rawB
			}
			out["properties"] = mergedSub
			req := intersectStrings(toStringSlice(a["required"]), toStringSlice(b["required"]))
			if len(req) > 0 {
				out["required"] = req
			} else {
				delete(out, "required")
			}
		}
	}
	if addlA, okA := a["additionalProperties"].(map[string]any); okA {
		if addlB, okB := b["additionalProperties"].(map[string]any); okB {
			out["additionalProperties"] = mergePropSchemas("", addlA, addlB)
		}
	}
	if _, ok := out["description"]; !ok {
		if desc, ok := b["description"]; ok {
			out["description"] = desc
		} else if hint, ok := nonObviousDescriptions[name]; ok {
			out["description"] = hint
		}
	}
	return out
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func stripNullType(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v == "null" {
			return nil
		}
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && s != "null" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		var out []string
		for _, s := range v {
			if s != "null" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func isNumberStringUnion(types []string) bool {
	return len(types) == 2 && slices.Contains(types, "number") && slices.Contains(types, "string")
}

func toStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func intersectStrings(a, b []string) []string {
	var out []string
	for _, s := range a {
		if slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}
