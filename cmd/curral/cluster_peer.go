package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"slices"
	"strconv"
)

func validatePeerFlags(f *clusterFlags) error {
	origins, err := parseWorkerOrigins([]string{"peer=" + f.peerGateway})
	if err != nil || origins["peer"] != f.peerGateway || f.peerGateway == f.quotaCoordinator || f.quotaCoordinator == "" || len(f.admission.Pools) == 0 {
		return errors.New("--peer-gateway requires a separate canonical HTTPS DNS origin, dedicated pools and --quota-coordinator")
	}
	_, port, err := net.SplitHostPort(f.peerListen)
	n, parseErr := strconv.ParseUint(port, 10, 16)
	if err != nil || parseErr != nil || n == 0 || f.peerListen == f.listen || f.peerCert == "" || f.peerKey == "" || !clusterDNSName(f.peerClientName) {
		return errors.New("peer overflow requires separate --peer-listen HOST:PORT, --peer-cert, --peer-key and exact DNS --peer-client-name")
	}
	return nil
}

func clusterPeerTLS(f *clusterFlags, client, public *tls.Config) (*tls.Config, error) {
	// Reuse worker chain, EKU and exact client SAN verification on a separate listener.
	pf := *f
	pf.clusterCert, pf.clusterKey, pf.gatewayName = f.peerCert, f.peerKey, f.peerClientName
	_, peer, err := clusterTLS("worker", &pf)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(peer.Certificates[0].Certificate[0])
	if err != nil {
		return nil, err
	}
	for _, cfg := range []*tls.Config{client, public} {
		if cfg == nil {
			continue
		}
		other, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
		if err != nil || bytes.Equal(leaf.RawSubjectPublicKeyInfo, other.RawSubjectPublicKeyInfo) {
			return nil, errors.New("peer server requires a separate key from public and cluster client TLS")
		}
		if cfg == client && !slices.Contains(other.DNSNames, f.peerClientName) {
			return nil, errors.New("cluster client certificate lacks --peer-client-name DNS SAN")
		}
	}
	return peer, nil
}
