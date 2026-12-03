package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Манифест лежит рядом с бинарником: plugins/<имя>.plugin.json.
// Агент не знает рутины по именам. Схема, подпись и промпты приходят из этого файла.

type pluginManifest struct {
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations map[string]any  `json:"annotations"`
	Prompts     []pluginPrompt  `json:"prompts"`
}

type pluginPrompt struct {
	Name        string            `json:"name"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Arguments   []pluginPromptArg `json:"arguments"`
	Template    string            `json:"template"`
}

type pluginPromptArg struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

type boundPrompt struct {
	pluginPrompt
	tool string
}

func manifestFile(dir, name string) string {
	return filepath.Join(dir, name+".plugin.json")
}

func loadPlugin(dir, name string) (pluginManifest, bool) {
	b, err := os.ReadFile(manifestFile(dir, name))
	if err != nil {
		return pluginManifest{}, false
	}
	var m pluginManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return pluginManifest{}, false
	}
	return m, true
}

func promptsFromPlugins(dir string) []boundPrompt {
	seen := map[string]bool{}
	var out []boundPrompt
	for _, r := range installedRoutines(dir) {
		m, ok := loadPlugin(dir, r.Name)
		if !ok {
			continue
		}
		for _, p := range m.Prompts {
			if p.Name == "" || p.Name == "inspect-machine" || seen[p.Name] {
				continue
			}
			seen[p.Name] = true
			out = append(out, boundPrompt{pluginPrompt: p, tool: r.Name})
		}
	}
	return out
}

func fillTemplate(text, tool string, args map[string]string) string {
	text = strings.ReplaceAll(text, "{{tool}}", tool)
	for key, value := range args {
		text = strings.ReplaceAll(text, "{{"+key+"}}", value)
	}
	return text
}

func validatePluginArgs(schema, args json.RawMessage) error {
	if len(schema) == 0 || string(schema) == "null" {
		return nil
	}
	var sch struct {
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
		AdditionalProperties *bool                      `json:"additionalProperties"`
	}
	if err := json.Unmarshal(schema, &sch); err != nil {
		return fmt.Errorf("plugin schema is invalid")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(args, &obj); err != nil {
		return fmt.Errorf("arguments must be an object")
	}
	for _, req := range sch.Required {
		raw, ok := obj[req]
		if !ok || string(raw) == "null" {
			return fmt.Errorf("%s is required", req)
		}
	}
	if sch.AdditionalProperties != nil && !*sch.AdditionalProperties {
		for key := range obj {
			if _, ok := sch.Properties[key]; !ok {
				return fmt.Errorf("unexpected argument %s", key)
			}
		}
	}
	for key, raw := range obj {
		prop, ok := sch.Properties[key]
		if !ok || string(raw) == "null" {
			continue
		}
		if err := checkProperty(prop, raw); err != nil {
			return fmt.Errorf("%s: %s", key, err.Error())
		}
	}
	return nil
}

func checkProperty(schema, raw json.RawMessage) error {
	var prop struct {
		Type      string `json:"type"`
		MinLength int    `json:"minLength"`
		MinItems  int    `json:"minItems"`
	}
	if err := json.Unmarshal(schema, &prop); err != nil {
		return err
	}
	switch prop.Type {
	case "":
		return nil
	case "object":
		if len(raw) == 0 || raw[0] != '{' {
			return fmt.Errorf("expected object")
		}
	case "string":
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("expected string")
		}
		if prop.MinLength > 0 && utf8.RuneCountInString(s) < prop.MinLength {
			return fmt.Errorf("shorter than %d", prop.MinLength)
		}
	case "boolean":
		if string(raw) != "true" && string(raw) != "false" {
			return fmt.Errorf("expected boolean")
		}
	case "integer":
		if !jsonInteger(raw) {
			return fmt.Errorf("expected integer")
		}
	case "number":
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil {
			return fmt.Errorf("expected number")
		}
	case "array":
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return fmt.Errorf("expected array")
		}
		if prop.MinItems > 0 && len(items) < prop.MinItems {
			return fmt.Errorf("needs at least %d items", prop.MinItems)
		}
	default:
		return fmt.Errorf("unsupported schema type %s", prop.Type)
	}
	return nil
}

func jsonInteger(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil || dec.More() {
		return false
	}
	return !strings.ContainsAny(n.String(), ".eE")
}
