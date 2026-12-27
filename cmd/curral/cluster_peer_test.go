package main

import (
	"crypto/tls"
	"crypto/x509"
	"slices"
	"strings"
	"testing"
)

func TestPeerGatewayFlags(t *testing.T) {
	base := clusterPoolTestArgs(t, "gateway")
	args := []string{"--peer-gateway=https://second.test:9543", "--peer-listen=:9543", "--peer-cert=peer.pem", "--peer-key=peer.key", "--peer-client-name=curral-gateway", "--quota-coordinator=https://quota.test:9444", "--quota-epoch=" + strings.Repeat("a", 32)}
	if _, err := parseClusterFlags("gateway", append(slices.Clone(base), args...)); err != nil {
		t.Fatal(err)
	}
	for i := range args {
		if _, err := parseClusterFlags("gateway", append(slices.Clone(base), slices.Delete(slices.Clone(args), i, i+1)...)); err == nil {
			t.Errorf("accepted missing %s", args[i])
		}
	}
	for _, bad := range []string{"--peer-gateway=http://second.test:9543", "--peer-gateway=https://127.0.0.1:9543", "--peer-gateway=https://second.test:9543/path", "--peer-gateway=https://user@second.test:9543", "--peer-client-name=*.test", "--peer-listen=127.0.0.1:8080", "--peer-listen=:0"} {
		if _, err := parseClusterFlags("gateway", append(append(slices.Clone(base), args...), bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := parseClusterFlags("worker", append(clusterPoolTestArgs(t, "worker"), args...)); err == nil {
		t.Fatal("worker accepted gateway flags")
	}
}

func TestPeerGatewayTLS(t *testing.T) {
	ca, _, leaf, client, _ := clusterCertificates(t, t.TempDir())
	f := &clusterFlags{serveFlags: &serveFlags{}, clusterCA: ca, clusterCert: client.cert, clusterKey: client.key, peerCert: leaf.cert, peerKey: leaf.key, peerClientName: "gateway.test"}
	outbound, _, err := clusterTLS("gateway", f)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := clusterPeerTLS(f, outbound, nil)
	if err != nil {
		t.Fatal(err)
	}
	if listener.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatal("peer mTLS disabled")
	}
	for _, name := range []string{"*.test", "other.test", "gateway.test"} {
		cert := &x509.Certificate{DNSNames: []string{name}}
		state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
		if (listener.VerifyConnection(state) == nil) != (name == "gateway.test") {
			t.Errorf("wrong client SAN decision for %s", name)
		}
	}
	if _, err := clusterPeerTLS(f, outbound, listener); err == nil {
		t.Fatal("reused public server key")
	}
	f.peerCert, f.peerKey = client.cert, client.key
	if _, err := clusterPeerTLS(f, outbound, nil); err == nil {
		t.Fatal("reused client leaf")
	}
}
