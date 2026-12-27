package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/lucasapassos/curral/internal/config"
)

// The offline signature authenticates a specific ordered set of definitions.
// It does not prove freshness or possession of the corresponding files.
type signedSnapshot struct {
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

const manifestPrefix = "curral/cluster/snapshot/v1\x00"
const manifestMax = 1 << 20

func manifestPayload(defaultDB string, definitions []map[string]any) ([]byte, error) {
	return json.Marshal(struct {
		Default   string           `json:"default"`
		Databases []map[string]any `json:"databases"`
	}{defaultDB, definitions})
}

func manifestRead(path string, max int64) ([]byte, error) {
	if !clusterLocalPath(path) {
		return nil, errors.New("expected local manifest or key path")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > max {
		return nil, errors.New("invalid manifest or key file")
	}
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil || int64(len(data)) != st.Size() {
		return nil, errors.New("incomplete manifest or key file")
	}
	return data, nil
}

func manifestKey(path, kind string) ([]byte, error) {
	data, err := manifestRead(path, 16<<10)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != kind || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected a single Ed25519 PEM key")
	}
	return block.Bytes, nil
}

func verifySnapshotSignature(path, keyPath string) ([]byte, error) {
	data, err := manifestRead(path, manifestMax)
	if err != nil {
		return nil, err
	}
	der, err := manifestKey(keyPath, "PUBLIC KEY")
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKIXPublicKey(der)
	pub, ok := key.(ed25519.PublicKey)
	if err != nil || !ok {
		return nil, errors.New("expected Ed25519 public key")
	}
	var signed signedSnapshot
	if jsonv2.Unmarshal(data, &signed, jsonv2.RejectUnknownMembers(true)) != nil ||
		!json.Valid(signed.Payload) || !ed25519.Verify(pub, append([]byte(manifestPrefix), signed.Payload...), signed.Signature) {
		return nil, errors.New("invalid snapshot signature or envelope")
	}
	return signed.Payload, nil
}

func checkSnapshotManifest(path, keyPath, defaultDB string, definitions []map[string]any) error {
	actual, err := verifySnapshotSignature(path, keyPath)
	if err != nil {
		return err
	}
	expected, err := manifestPayload(defaultDB, definitions)
	if err != nil || !bytes.Equal(expected, actual) {
		return errors.New("signed snapshot does not match verified catalog")
	}
	return nil
}

func runSnapshotManifest(args []string) error {
	fs := flag.NewFlagSet("snapshot-manifest", flag.ContinueOnError)
	catalog := fs.String("catalog", "", "local read-only snapshot catalog to sign")
	private := fs.String("private-key", "", "offline PKCS#8 Ed25519 signing key file (PEM)")
	public := fs.String("public-key", "", "trusted Ed25519 public key file for signature verification (PEM)")
	path := fs.String("manifest", "", "signed manifest file, created exclusively when signing")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if err := applyEnv(fs); err != nil {
		return err
	}
	if fs.NArg() != 0 || !clusterLocalPath(*path) {
		return errors.New("expected --manifest FILE")
	}
	if *public != "" && *private == "" && *catalog == "" {
		payload, err := verifySnapshotSignature(*path, *public)
		if err != nil {
			return err
		}
		fmt.Println(clusterSHA256(payload))
		return nil
	}
	if *public != "" || *private == "" || *catalog == "" {
		return errors.New("supply --catalog and --private-key for signing or only --public-key for verification")
	}
	der, err := manifestKey(*private, "PRIVATE KEY")
	if err != nil {
		return err
	}
	key, err := x509.ParsePKCS8PrivateKey(der)
	priv, ok := key.(ed25519.PrivateKey)
	if err != nil || !ok {
		return errors.New("expected PKCS#8 Ed25519 private key")
	}
	cat, err := config.LoadCatalog(*catalog)
	if err != nil {
		return errors.New("invalid snapshot catalog")
	}
	definitions, files, err := verifyClusterCatalog(context.Background(), cat)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := file.verify(); err != nil {
			return err
		}
	}
	payload, err := manifestPayload(cat.Default, definitions)
	if err != nil {
		return err
	}
	data, err := json.Marshal(signedSnapshot{payload, ed25519.Sign(priv, append([]byte(manifestPrefix), payload...))})
	if err != nil || len(data) > manifestMax {
		return errors.New("snapshot manifest exceeds 1 MiB")
	}
	out, err := os.OpenFile(*path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	fmt.Println(clusterSHA256(payload))
	return nil
}
