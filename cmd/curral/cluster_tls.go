package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"slices"
)

func clusterTLS(mode string, f *clusterFlags) (client, listener *tls.Config, err error) {
	for _, path := range []string{f.clusterCA, f.clusterCert, f.clusterKey, f.tlsCert, f.tlsKey} {
		if path != "" {
			if _, err := clusterRegularFile(path); err != nil {
				return nil, nil, fmt.Errorf("TLS input: %w", err)
			}
		}
	}
	pemBytes, err := os.ReadFile(f.clusterCA)
	if err != nil {
		return nil, nil, err
	}
	pemBytes = bytes.TrimSpace(pemBytes)
	if len(pemBytes) == 0 {
		return nil, nil, errors.New("--cluster-ca contains no CA certificates")
	}
	roots := x509.NewCertPool()
	for rest := pemBytes; len(rest) != 0; {
		block, tail := pem.Decode(rest)
		if !bytes.HasPrefix(rest, []byte("-----BEGIN CERTIFICATE-----")) || block == nil || block.Type != "CERTIFICATE" {
			return nil, nil, errors.New("--cluster-ca must contain PEM CA certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.BasicConstraintsValid || !cert.IsCA {
			return nil, nil, errors.New("--cluster-ca contains an invalid CA certificate")
		}
		roots.AddCert(cert)
		rest = bytes.TrimSpace(tail)
	}
	cert, err := tls.LoadX509KeyPair(f.clusterCert, f.clusterKey)
	if err != nil {
		return nil, nil, fmt.Errorf("cluster key pair: %w", err)
	}
	intermediates := x509.NewCertPool()
	for _, der := range cert.Certificate[1:] {
		intermediate, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, nil, errors.New("invalid cluster certificate chain")
		}
		intermediates.AddCert(intermediate)
	}
	usage := x509.ExtKeyUsageClientAuth
	if mode == "worker" {
		usage = x509.ExtKeyUsageServerAuth
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || leaf.IsCA || !slices.ContainsFunc(leaf.DNSNames, clusterDNSName) {
		return nil, nil, errors.New("cluster certificate needs a leaf with a concrete DNS SAN")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{usage},
	}); err != nil {
		return nil, nil, fmt.Errorf("cluster certificate verification: %w", err)
	}
	if mode == "worker" {
		return nil, &tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 ||
					!slices.Contains(state.PeerCertificates[0].DNSNames, f.gatewayName) {
					return errors.New("client certificate requires the exact gateway DNS SAN")
				}
				return nil
			},
		}, nil
	}
	client = &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, RootCAs: roots,
	}
	if f.tlsCert != "" {
		public, err := tls.LoadX509KeyPair(f.tlsCert, f.tlsKey)
		if err != nil {
			return nil, nil, fmt.Errorf("public TLS key pair: %w", err)
		}
		publicLeaf, err := x509.ParseCertificate(public.Certificate[0])
		if err != nil || bytes.Equal(publicLeaf.RawSubjectPublicKeyInfo, leaf.RawSubjectPublicKeyInfo) {
			return nil, nil, errors.New("public TLS requires a certificate with a separate key from cluster TLS")
		}
		listener = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{public}}
	}
	return client, listener, nil
}
