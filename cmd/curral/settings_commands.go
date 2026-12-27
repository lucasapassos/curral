package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Find the service for commands that don't already name it. Consume flag
// arguments using the CLI grammar so a value that looks like --config
// cannot accidentally select a file.
func diagnosticMode(args []string) (string, error) {
	path := os.Getenv("CURRAL_CONFIG")
	booleans := map[string]bool{}
	for _, mode := range serviceModes {
		serviceFlags(mode).VisitAll(func(fl *flag.Flag) {
			booleans[fl.Name] = settingKind(fl.Value) == "boolean"
		})
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "--" {
			break
		}
		name, value, eq := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if name == "h" || name == "help" {
			return "serve", nil
		}
		if !eq && !booleans[name] {
			i++
			if i >= len(args) {
				return "", fmt.Errorf("--%s requires an argument", name)
			}
			value = args[i]
		}
		if name == "config" {
			path = value
		}
	}
	path, err := settingsPath(path, len(args) == 0 && os.Getenv("CURRAL_CATALOG") == "")
	if err != nil {
		return "", err
	}
	if path == "" {
		return "serve", nil
	}
	tree, err := readSettings(path)
	if err != nil {
		return "", err
	}
	if tree["mode"] == nil {
		return "serve", nil
	}
	mode := tree.value("mode")
	for _, m := range serviceModes {
		if mode == m {
			return mode, nil
		}
	}
	return "", errors.New("mode must be serve, gateway, worker or quota-coordinator")
}

func runConfigCommand(args []string, w io.Writer) error {
	if len(args) == 1 && args[0] == "schema" {
		return writeSchema(w, false)
	}
	if len(args) == 0 || args[0] != "show" {
		return errors.New("usage: curral config show [--config PATH] [flags] | curral config schema")
	}
	mode, err := diagnosticMode(args[1:])
	if err != nil {
		return err
	}
	fs := inspectionFlags(mode)
	if err := parseSettings(fs, mode, args[1:]); err != nil {
		return err
	}
	result := map[string]any{}
	fs.VisitAll(func(f *flag.Flag) {
		val := f.Value.String()
		switch f.Name {
		case "mask-salt", "jev-key", "allowed-path", "oidc-issuer", "etcd-endpoints", "worker", "peer-gateway", "quota-coordinator":
			if val != "" {
				result[f.Name] = "[redacted]"
			}
		case "config":
			if val != "" {
				result[f.Name] = val
			}
		default:
			if list, ok := f.Value.(*listFlag); ok {
				result[f.Name] = []string(*list)
			} else if g, ok := f.Value.(flag.Getter); ok {
				result[f.Name] = g.Get()
			} else if val != "" {
				result[f.Name] = val
			}
		}
	})
	return yaml.NewEncoder(w).Encode(map[string]any{"mode": mode, "flags": result})
}

func inspectionFlags(mode string) *flag.FlagSet {
	fs := serviceFlags(mode)
	// Func flags normally have no String representation. Capture their
	// successful values without changing the parser or opening credentials.
	fs.VisitAll(func(f *flag.Flag) {
		if _, ok := f.Value.(flag.Getter); !ok {
			if _, ok := f.Value.(*listFlag); !ok {
				f.Value = &recordedFlag{Value: f.Value}
			}
		}
	})
	return fs
}

type recordedFlag struct {
	flag.Value
	value string
}

func (f *recordedFlag) Set(s string) error {
	if err := f.Value.Set(s); err != nil {
		return err
	}
	f.value = s
	return nil
}
func (f *recordedFlag) String() string { return f.value }

func runDiagnostics(command string, args []string) error {
	mode, err := diagnosticMode(args)
	if err != nil {
		return err
	}
	if command == "doctor" {
		fs := inspectionFlags(mode)
		if err := parseSettings(fs, mode, args); err != nil {
			return err
		}
		if err := doctorFiles(fs); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Local paths, TLS pairs and listener settings OK (%s)\n", mode)
	}
	switch mode {
	case "gateway", "worker":
		err = runClusterService(mode, args, true)
	case "quota-coordinator":
		err = coordinatorService(args, true)
	default:
		err = runServe(args, true)
	}
	if err == nil && command == "doctor" {
		fmt.Fprintf(os.Stderr, "Configuration OK (%s)\n", mode)
	}
	return err
}

// Inspect local prerequisites without binding sockets or contacting workers.
func doctorFiles(fs *flag.FlagSet) error {
	get := func(name string) string {
		if f := fs.Lookup(name); f != nil {
			return f.Value.String()
		}
		return ""
	}
	var problems []error
	seen := map[string]string{}
	for _, name := range []string{"listen", "metrics-listen", "flight-listen", "peer-listen", "etcd-readiness-listen"} {
		addr := get(name)
		if addr == "" {
			continue
		}
		if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
			problems = append(problems, fmt.Errorf("--%s requires host:port", name))
		} else if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			problems = append(problems, fmt.Errorf("--%s requires a numeric port in range", name))
		} else if port != "0" && seen[addr] != "" {
			problems = append(problems, fmt.Errorf("--%s conflicts with --%s", name, seen[addr]))
		}
		seen[addr] = name
	}
	for _, pair := range [][2]string{{"tls-cert", "tls-key"}, {"cluster-cert", "cluster-key"}, {"etcd-cert", "etcd-key-file"}, {"peer-cert", "peer-key"}} {
		cert, key := get(pair[0]), get(pair[1])
		if cert == "" && key == "" {
			continue
		}
		kp, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			problems = append(problems, fmt.Errorf("check --%s and --%s: %w", pair[0], pair[1], err))
			continue
		}
		leaf, err := x509.ParseCertificate(kp.Certificate[0])
		if err != nil || time.Now().Before(leaf.NotBefore) || time.Now().After(leaf.NotAfter) {
			problems = append(problems, fmt.Errorf("--%s certificate invalid or outside its validity period", pair[0]))
		}
	}
	for _, name := range []string{"temp-dir", "audit-log", "epoch-file", "worker-fence-file", "gateway-journal"} {
		path := get(name)
		if path == "" || (name == "audit-log" && path == "-") {
			continue
		}
		if err := doctorOutput(name, path); err != nil {
			problems = append(problems, fmt.Errorf("--%s: %w", name, err))
		}
	}
	return errors.Join(problems...)
}

// Probe new file creation in the parent, never inside a live journal.
// Existing audit files are checked without creating, truncating or writing.
func doctorOutput(name, path string) error {
	info, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if info != nil {
		switch name {
		case "gateway-journal":
			if !info.IsDir() {
				return errors.New("expected a journal directory")
			}
			return nil
		case "audit-log":
			if info.IsDir() {
				return errors.New("expected an audit file")
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			return f.Close()
		}
	}
	dir := filepath.Dir(path)
	if name == "temp-dir" {
		dir = path
	}
	probe, err := os.CreateTemp(dir, ".curral-doctor-*")
	if err != nil {
		return err
	}
	return errors.Join(probe.Close(), os.Remove(probe.Name()))
}
