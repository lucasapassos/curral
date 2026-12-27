package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"time"
)

// Each lab pins two fresh self-signed leaves in memory. There is no system
// trust, shared CA, on-disk key, or hostname wildcard.
func labTLS() (server, client *tls.Config, err error) {
	const worker = "worker.lab.invalid"
	const gateway = "gateway.lab.invalid"
	s, err := labIdentity(worker, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return nil, nil, err
	}
	c, err := labIdentity(gateway, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return nil, nil, err
	}
	clients, servers := x509.NewCertPool(), x509.NewCertPool()
	clients.AddCert(c.Leaf)
	servers.AddCert(s.Leaf)
	server = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{s},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients, VerifyConnection: labPeer(gateway)}
	client = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{c},
		ServerName: worker, RootCAs: servers, VerifyConnection: labPeer(worker)}
	return server, client, nil
}

func labPeer(name string) func(tls.ConnectionState) error {
	return func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errLabStream
		}
		leaf := state.PeerCertificates[0]
		if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != name || len(leaf.IPAddresses)+len(leaf.URIs)+len(leaf.EmailAddresses) != 0 {
			return errLabStream
		}
		return nil
	}
}

func labIdentity(name string, usage x509.ExtKeyUsage) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(int64(usage)), DNSNames: []string{name},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
