package main

import (
	"encoding/json"
	"flag"
	"io"
	"maps"
	"slices"
	"strings"
)

var serviceModes = []string{"serve", "gateway", "worker", "quota-coordinator"}

type schemaObject = map[string]any

func (f settingField) description(fs *flag.FlagSet) string {
	if f.name != "" {
		usage := fs.Lookup(f.name).Usage
		if f.prefix != "" {
			usage = "Worker IDs for this dedicated pool. Supply the same bindings on every gateway and worker."
		}
		if f.file {
			usage = strings.TrimSuffix(usage, ".") + ". Relative paths resolve beside this YAML file."
		}
		return usage
	}
	switch f.path {
	case "gateway.discovery.type":
		return "Use file with a versioned inventory path or static with a list of workers."
	case "addons.agent.config":
		return "Path to agent.yaml. Requires a build with the agent tag."
	case "addons.documents.config":
		return "Path to documents.yaml for the semantic document store and search."
	default:
		return "Load this add-on at startup. When false, its configuration file is ignored."
	}
}

func objectSchema() schemaObject {
	return schemaObject{"type": "object", "additionalProperties": false, "properties": schemaObject{}}
}

func modeSchema(mode string) schemaObject {
	fs := serviceFlags(mode)
	root := objectSchema()
	props := root["properties"].(schemaObject)
	props["version"] = schemaObject{"const": 1}
	root["required"] = []string{"version"}
	if mode != "documents" {
		props["mode"] = schemaObject{"const": mode}
		if mode != "serve" {
			root["required"] = []string{"version", "mode"}
		}
	} else {
		root["required"] = []string{"version", "dir"}
	}
	fields := settingFields(fs, mode)
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		f := fields[key]
		cur := props
		parts := strings.Split(key, ".")
		for _, k := range parts[:len(parts)-1] {
			if cur[k] == nil {
				cur[k] = objectSchema()
			}
			cur = cur[k].(schemaObject)["properties"].(schemaObject)
		}
		leaf := schemaObject{"type": f.kind, "description": f.description(fs)}
		switch f.kind {
		case "duration":
			leaf["type"] = "string"
			leaf["examples"] = []string{"5s", "2m"}
		case "array":
			leaf["minItems"] = 1
			leaf["items"] = schemaObject{"type": "string", "minLength": 1}
		case "string":
			if !f.allowsEmptyString() {
				leaf["minLength"] = 1
			}
		}
		switch key {
		case "scope":
			leaf["enum"] = []string{"all", "schema"}
		case "validateNames", "validateSQL":
			leaf["enum"] = []string{"off", "warn", "strict"}
		case "logging.format":
			leaf["enum"] = []string{"text", "json"}
		case "gateway.routing.mode":
			leaf["enum"] = []string{"off", "shadow", "affinity", "capacity-shadow", "capacity", "adaptive-shadow", "adaptive"}
		}
		if key == "gateway.discovery.type" {
			leaf["enum"] = []string{"file", "static"}
		}
		if strings.HasPrefix(key, "gateway.workloads.") && strings.HasSuffix(key, ".slots") {
			leaf["minimum"] = 0
		}
		if strings.HasSuffix(key, ".principals") {
			leaf["uniqueItems"] = true
			leaf["items"] = schemaObject{"type": "string", "pattern": "^(basic|api_key):.+"}
		}
		cur[parts[len(parts)-1]] = leaf
	}
	if mode == "serve" {
		for _, addon := range []string{"documents", "agent"} {
			a := props["addons"].(schemaObject)["properties"].(schemaObject)[addon].(schemaObject)
			a["required"] = []string{"enabled"}
			a["if"] = schemaObject{"properties": schemaObject{"enabled": schemaObject{"const": true}}}
			a["then"] = schemaObject{"required": []string{"config"}}
		}
	}
	return root
}

func writeSchema(w io.Writer, documents bool) error {
	root := schemaObject{"title": "Curral service settings"}
	if documents {
		root = modeSchema("documents")
		root["title"] = "Curral semantic documents"
	} else {
		var modes []schemaObject
		for _, m := range serviceModes {
			modes = append(modes, modeSchema(m))
		}
		root["oneOf"] = modes
	}
	root["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(root)
}
