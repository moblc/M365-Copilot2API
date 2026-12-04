package web

import (
	"encoding/json"
	"fmt"
	"math"
)

func toolFunction(name string, tools []map[string]any) map[string]any {
	for _, t := range tools {
		f, _ := t["function"].(map[string]any)
		if n, _ := f["name"].(string); n == name {
			return f
		}
	}
	return nil
}

func schemaValid(args map[string]any, fn map[string]any) error {
	params, _ := fn["parameters"].(map[string]any)
	if params == nil {
		return nil
	}
	return validateJSONSchema(args, params, "arguments")
}

func schemaAllowsNull(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	if nb, ok := schema["nullable"].(bool); ok && nb {
		return true
	}
	if typ, ok := schema["type"].(string); ok && typ == "null" {
		return true
	}
	if types, ok := schema["type"].([]any); ok {
		for _, raw := range types {
			if s, _ := raw.(string); s == "null" {
				return true
			}
		}
	}
	for _, comb := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[comb].([]any); ok {
			for _, raw := range branches {
				if sub, ok := raw.(map[string]any); ok && schemaAllowsNull(sub) {
					return true
				}
			}
		}
	}
	return false
}

func schemaPrimaryTypes(schema map[string]any) []string {
	if schema == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if t != "" && t != "null" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if typ, ok := schema["type"].(string); ok {
		add(typ)
	}
	if types, ok := schema["type"].([]any); ok {
		for _, raw := range types {
			if s, _ := raw.(string); s != "" {
				add(s)
			}
		}
	}
	for _, comb := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[comb].([]any); ok {
			for _, raw := range branches {
				if sub, ok := raw.(map[string]any); ok {
					for _, t := range schemaPrimaryTypes(sub) {
						add(t)
					}
				}
			}
		}
	}
	return out
}

func validateJSONSchema(value any, schema map[string]any, path string) error {
	if value == nil && schemaAllowsNull(schema) {
		return nil
	}
	for _, comb := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[comb].([]any); ok && len(branches) > 0 {
			var lastErr error
			matched := false
			for _, raw := range branches {
				sub, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if err := validateJSONSchema(value, sub, path); err == nil {
					matched = true
					break
				} else {
					lastErr = err
				}
			}
			if !matched {
				if lastErr != nil {
					return lastErr
				}
				return fmt.Errorf("%s did not match %s schema", path, comb)
			}
		}
	}
	if enums, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enums {
			a, _ := json.Marshal(value)
			b, _ := json.Marshal(e)
			if string(a) == string(b) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s is not an allowed enum value", path)
		}
	}
	if types, ok := schema["type"].([]any); ok && len(types) > 0 {
		var lastErr error
		for _, raw := range types {
			ts, _ := raw.(string)
			if ts == "" {
				continue
			}
			if err := validateSingleSchemaType(value, ts, schema, path); err == nil {
				return nil
			} else {
				lastErr = err
			}
		}
		if lastErr != nil {
			return lastErr
		}
		return nil
	}
	typ, _ := schema["type"].(string)
	return validateSingleSchemaType(value, typ, schema, path)
}

func validateSingleSchemaType(value any, typ string, schema map[string]any, path string) error {
	switch typ {
	case "object":
		m, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s must be object", path)
		}
		if req, ok := schema["required"].([]any); ok {
			for _, raw := range req {
				n, _ := raw.(string)
				if _, yes := m[n]; !yes {
					return fmt.Errorf("missing required argument %s", n)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		if ap, ok := schema["additionalProperties"].(bool); ok && !ap {
			for n := range m {
				if _, yes := props[n]; !yes {
					return fmt.Errorf("%s.%s is not allowed", path, n)
				}
			}
		}
		for n, v := range m {
			if ps, ok := props[n].(map[string]any); ok {
				if err := validateJSONSchema(v, ps, path+"."+n); err != nil {
					return err
				}
			}
		}
	case "array":
		a, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%s must be array", path)
		}
		if item, ok := schema["items"].(map[string]any); ok {
			for i, v := range a {
				if err := validateJSONSchema(v, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("%s must be string", path)
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return fmt.Errorf("%s must be number", path)
		}
	case "integer":
		n, ok := value.(float64)
		if !ok || math.Trunc(n) != n {
			return fmt.Errorf("%s must be integer", path)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s must be boolean", path)
		}
	case "null":
		if value != nil {
			return fmt.Errorf("%s must be null", path)
		}
	}
	return nil
}
