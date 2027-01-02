package abconfirm

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clientPEM returns a client certificate and key in one PEM, like the file of
// the kubelet.
func clientPEM(t *testing.T, commonName string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: commonName}, NotAfter: time.Now().Add(time.Hour)}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})...)
}

func TestKubeletNode(t *testing.T) {
	var annotation string
	lease := `{"spec":{"renewTime":"2027-01-01T10:00:00.000001Z","leaseDurationSeconds":40}}`
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) != 1 {
			t.Error("no client certificate")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/nodes/node-1":
			_, _ = io.WriteString(w, `{"status":{"nodeInfo":{"bootID":"boot"},"conditions":[{"type":"DiskPressure","status":"False"},{"type":"Ready","status":"True"}]}}`)
		case "GET /apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/node-1":
			_, _ = io.WriteString(w, lease)
		case "PATCH /api/v1/nodes/node-1":
			var patch struct {
				Metadata struct{ Annotations map[string]string }
			}
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || r.Header.Get("Content-Type") != "application/merge-patch+json" {
				t.Errorf("patch: %v, %v", err, r.Header)
			}
			annotation = patch.Metadata.Annotations[Annotation]
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	dir := t.TempDir()
	node := &KubeletNode{Kubeconfig: filepath.Join(dir, "kubelet.conf")}
	if _, err := node.Health(t.Context()); err == nil {
		t.Fatal("healthy without a kubeconfig")
	}
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	client := filepath.Join(dir, "client")
	serverName := ""
	configure := func(ca, url, name string) {
		t.Helper()
		text := fmt.Sprintf("clusters:\n- cluster: {server: %q, tls-server-name: %q, certificate-authority-data: %s}\nusers:\n- user: {client-certificate: %s, client-key: %s}\n", url, serverName, ca, client, filepath.Base(client))
		for path, data := range map[string][]byte{client: clientPEM(t, name), node.Kubeconfig: []byte(text)} {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	configure(ca, server.URL, "system:node:node-1")
	if h, err := node.Health(t.Context()); err != nil || h != (Health{Ready: true, BootID: "boot", Lease: time.Date(2027, 1, 1, 10, 0, 0, 1000, time.UTC), LeaseDuration: 40 * time.Second}) {
		t.Fatalf("health = %+v, %v", h, err)
	}
	if err := node.Report(t.Context(), Report{Version: 1, Slot: "b", UpgradeID: "u1", Phase: PhaseTrial, BootID: "boot"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"v":1,"slot":"b","upgradeID":"u1","phase":"trial","bootID":"boot"}`; annotation != want {
		t.Fatalf("annotation = %s", annotation)
	}

	lease = `{"spec":{"leaseDurationSeconds":40}}`
	if _, err := node.Health(t.Context()); err == nil {
		t.Error("healthy with a Lease that was never renewed")
	}

	other := base64.StdEncoding.EncodeToString([]byte(strings.SplitAfter(string(clientPEM(t, "other CA")), "-----END CERTIFICATE-----\n")[0]))
	for name, set := range map[string]func(){
		"other CA":   func() { configure(other, server.URL, "system:node:node-1") },
		"http":       func() { configure(ca, strings.Replace(server.URL, "https", "http", 1), "system:node:node-1") },
		"not a node": func() { configure(ca, server.URL, "admin") },
		"server name": func() {
			serverName = "other.example"
			configure(ca, server.URL, "system:node:node-1")
			serverName = ""
		},
		"no Node": func() { configure(ca, server.URL, "system:node:node-2") },
	} {
		set()
		if _, err := node.Health(t.Context()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	configure(other, strings.Replace(server.URL, "https://", "https://kubelet-user:pw@", 1)+"?token=kubelet-query", "system:node:node-1")
	if _, err := node.Health(t.Context()); err == nil || strings.Contains(err.Error(), "kubelet-") {
		t.Errorf("error with a user in the URL: %v", err)
	}
	configure(ca, "https:kubelet-user:pw@api.example", "system:node:node-1")
	if _, err := node.Health(t.Context()); err == nil || strings.Contains(err.Error(), "kubelet-") {
		t.Errorf("error for a URL without a host: %v", err)
	}
}
