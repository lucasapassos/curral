package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const systemSettings = "/etc/curral/curral.yaml"
const settingsLimit = 1 << 20

// Don't implicitly execute catalog initialization SQL from the working directory.
func settingsPath(path string, automatic bool) (string, error) {
	if path == "" && automatic {
		if _, err := os.Stat(systemSettings); err == nil {
			path = systemSettings
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	if path == "" {
		return "", nil
	}
	return filepath.Abs(path)
}

type settingsTree map[string]*yaml.Node

func readSettings(path string) (settingsTree, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > settingsLimit {
		return nil, fmt.Errorf("%s must be a regular YAML file up to 1 MiB", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, settingsLimit+1))
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc yaml.Node
	if len(b) > settingsLimit || dec.Decode(&doc) != nil || len(doc.Content) != 1 || dec.Decode(&yaml.Node{}) != io.EOF {
		return nil, fmt.Errorf("%s: expected a single YAML document", path)
	}
	tree := settingsTree{}
	if err := tree.unpack(doc.Content[0], ""); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if v := tree["version"]; v == nil || v.ShortTag() != "!!int" || v.Value != "1" {
		return nil, fmt.Errorf("%s: expected version: 1", path)
	}
	delete(tree, "version")
	return tree, nil
}

func (t settingsTree) unpack(n *yaml.Node, prefix string) error {
	if n.Kind != yaml.MappingNode || n.ShortTag() != "!!map" || len(prefix) > 150 {
		return fmt.Errorf("expected a mapping at line %d", n.Line)
	}
	seen := map[string]bool{}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" || k.Value == "" || strings.Contains(k.Value, ".") || seen[k.Value] {
			return fmt.Errorf("invalid or duplicate key on line %d", k.Line)
		}
		seen[k.Value] = true
		key := prefix + k.Value
		if v.Kind == yaml.MappingNode && len(v.Content) > 0 {
			if err := t.unpack(v, key+"."); err != nil {
				return err
			}
		} else {
			t[key] = v
		}
	}
	return nil
}

func (t settingsTree) value(key string) string {
	if n := t[key]; n != nil {
		return n.Value
	}
	return ""
}

func (s settingField) values(n *yaml.Node, base string) ([]string, error) {
	invalid := fmt.Errorf("line %d: %s must be %s", n.Line, s.path, s.kind)
	nodes := []*yaml.Node{n}
	if s.kind == "array" {
		if n.Kind != yaml.SequenceNode || n.ShortTag() != "!!seq" || len(n.Content) == 0 {
			return nil, fmt.Errorf("line %d: %s requires a nonempty list of strings", n.Line, s.path)
		}
		nodes = n.Content
	}
	var out []string
	for _, node := range nodes {
		if node.Kind != yaml.ScalarNode {
			return nil, invalid
		}
		v := node.Value
		switch s.kind {
		case "boolean":
			if node.ShortTag() != "!!bool" || (!strings.EqualFold(v, "true") && !strings.EqualFold(v, "false")) {
				return nil, invalid
			}
		case "integer":
			if node.ShortTag() != "!!int" {
				return nil, invalid
			}
		case "number":
			if node.ShortTag() != "!!int" && node.ShortTag() != "!!float" {
				return nil, invalid
			}
		default:
			emptyAllowed := v == "" && s.allowsEmptyString()
			if node.ShortTag() != "!!str" || (!emptyAllowed && strings.TrimSpace(v) == "") {
				return nil, invalid
			}
		}
		if s.file && !filepath.IsAbs(v) && !(s.name == "audit-log" && v == "-") {
			v = filepath.Join(base, v)
		}
		out = append(out, s.prefix+v)
	}
	return out, nil
}

// The flag parser remains the sole owner of conversions and operational
// validation. Whole lists are replaced when supplied by a higher layer.
func parseSettings(fs *flag.FlagSet, mode string, args []string) error {
	path := fs.String("config", "", "versioned curral.yaml (CURRAL_CONFIG, or /etc/curral/curral.yaml for a bare command)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional argument")
	}
	if err := applyEnv(fs); err != nil {
		return err
	}
	var err error
	*path, err = settingsPath(*path, len(args) == 0 && os.Getenv("CURRAL_CATALOG") == "")
	if err != nil || *path == "" {
		return err
	}
	tree, err := readSettings(*path)
	if err != nil {
		return err
	}
	if mode != "serve" && tree["mode"] == nil {
		return fmt.Errorf("%s: missing mode: %s", *path, mode)
	}
	if n := tree["mode"]; n != nil {
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" || n.Value != mode {
			return fmt.Errorf("%s: mode must be %s", *path, mode)
		}
		delete(tree, "mode")
	}
	overrides := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { overrides[fl.Name] = true })
	fs.VisitAll(func(fl *flag.Flag) {
		if _, ok := os.LookupEnv(settingEnv(fl.Name)); ok {
			overrides[fl.Name] = true
		}
	})
	return applySettings(fs, mode, *path, tree, overrides)
}

func applySettings(fs *flag.FlagSet, mode, path string, tree settingsTree, overrides map[string]bool) error {
	fields := settingFields(fs, mode)
	special := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(tree)) {
		field, ok := fields[key]
		if !ok {
			return fmt.Errorf("%s:%d: unknown %s setting %q", path, tree[key].Line, mode, key)
		}
		values, err := field.values(tree[key], filepath.Dir(path))
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if field.name == "" {
			special[key] = values[0]
			continue
		}
		if overrides[field.name] {
			continue
		}
		for _, val := range values {
			if err := fs.Set(field.name, val); err != nil {
				return fmt.Errorf("%s:%d: invalid %s (--%s)", path, tree[key].Line, key, field.name)
			}
		}
	}
	if typ, ok := special["gateway.discovery.type"]; ok {
		if (typ != "file" && typ != "static") || typ == "file" && tree["gateway.discovery.path"] == nil || typ == "static" && tree["gateway.discovery.workers"] == nil {
			return errors.New("gateway.discovery.type requires file with path or static with workers")
		}
	}
	if mode == "documents" && tree["dir"] == nil && !overrides["docs-dir"] {
		return fmt.Errorf("%s: missing dir", path)
	}
	for _, addon := range []string{"agent", "documents"} {
		key := "addons." + addon + "."
		enabled, declared := special[key+"enabled"]
		configPath := special[key+"config"]
		if !declared {
			if configPath != "" {
				return fmt.Errorf("%senabled is required with config", key)
			}
			continue
		}
		if !strings.EqualFold(enabled, "true") {
			continue
		}
		if configPath == "" {
			return fmt.Errorf("%sconfig is required when enabled", key)
		}
		if addon == "agent" {
			if !overrides["agent"] {
				if err := fs.Set("agent", configPath); err != nil {
					return err
				}
			}
			continue
		}
		docs, err := readSettings(configPath)
		if err != nil {
			return fmt.Errorf("addons.documents: %w", err)
		}
		if err := applySettings(fs, "documents", configPath, docs, overrides); err != nil {
			return err
		}
	}
	return nil
}
