// Package scaffold assembles private Curral starter directories.
package scaffold

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	inittemplates "github.com/lucasapassos/curral/examples/init"
	"github.com/lucasapassos/curral/internal/auth"
)

func files(profile string) (map[string][]byte, error) {
	switch profile {
	case "standalone", "gateway", "worker", "kubernetes":
	default:
		return nil, fmt.Errorf("unknown init profile %q", profile)
	}
	out := map[string][]byte{}
	add := func(name, src string) error {
		data, err := inittemplates.Files.ReadFile(src)
		if err == nil {
			out[name] = data
		}
		return err
	}
	err := fs.WalkDir(inittemplates.Files, profile, func(src string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return add(strings.TrimPrefix(src, profile+"/"), src)
	})
	if err != nil {
		return nil, err
	}
	if profile == "gateway" || profile == "worker" {
		if err := add("catalog.yaml", "shared/snapshot.yaml"); err != nil {
			return nil, err
		}
	}
	users := "users.yaml"
	if profile == "kubernetes" {
		users = "config/users.yaml"
	} else {
		for _, name := range []string{"policies/policy.rego", "policies/roles.yaml"} {
			if err := add(name, "shared/"+name); err != nil {
				return nil, err
			}
		}
	}
	if profile != "worker" {
		if err := add(users, "shared/users.yaml.tmpl"); err != nil {
			return nil, err
		}
		password := rand.Text()
		hash, err := auth.Hash(password)
		if err != nil {
			return nil, err
		}
		out[users] = bytes.ReplaceAll(out[users], []byte("{{PASSWORD_HASH}}"), []byte(hash))
		out[".credentials/.gitignore"] = []byte("*\n")
		out[".credentials/reader.password"] = []byte(password + "\n")
	}
	return out, nil
}

// Init creates a profile without merging into existing configuration trees.
// Each managed subdirectory is private and exclusively created, so existing
// symlinks or configuration files cannot redirect a write.
func Init(dir, profile string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("--dir must not be empty")
	}
	out, err := files(profile)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Clean(dir))
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a directory at %s", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	var dirs, names []string
	for name := range out {
		if parent := path.Dir(name); parent != "." && !slices.Contains(dirs, parent) {
			dirs = append(dirs, parent)
		}
		names = append(names, name)
	}
	slices.Sort(dirs)
	slices.Sort(names)
	// Check all conflicts before creating even the first credential.
	for _, name := range append(slices.Clone(dirs), names...) {
		if _, err := root.Lstat(name); err == nil {
			return fmt.Errorf("refusing to overwrite %s", filepath.Join(dir, name))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	var created []string
	defer func() {
		for _, name := range slices.Backward(created) {
			_ = root.Remove(name)
		}
	}()
	for _, d := range dirs {
		if err := root.Mkdir(d, 0700); err != nil {
			return err
		}
		created = append(created, d)
	}
	for _, name := range names {
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		created = append(created, name)
		_, writeErr := f.Write(out[name])
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	}
	created = nil
	return nil
}
