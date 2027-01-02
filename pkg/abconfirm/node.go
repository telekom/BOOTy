package abconfirm

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Annotation is the annotation of the Node that holds the Report.
const Annotation = "booty.telekom.com/ab"

// maxResponse limits an answer of the API server: a Node with many images has
// some 100 KiB.
const maxResponse = 8 << 20

// KubeletNode reads and annotates the own Node with the credentials of the
// kubelet. It reads the files for each request, because the kubelet writes
// them when it joins and renews its certificate. client-go would add some
// 20 MiB for these three requests.
type KubeletNode struct {
	// Kubeconfig is the kubeconfig of the kubelet.
	Kubeconfig string
}

type kubeconfig struct {
	Clusters []struct {
		Cluster struct {
			Server string `yaml:"server"`
			CA     string `yaml:"certificate-authority"`
			CAB64  string `yaml:"certificate-authority-data"`
			Name   string `yaml:"tls-server-name"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Users []struct {
		User struct {
			Cert    string `yaml:"client-certificate"`
			CertB64 string `yaml:"client-certificate-data"`
			Key     string `yaml:"client-key"`
			KeyB64  string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
}

// Health implements Node.
func (n *KubeletNode) Health(ctx context.Context) (Health, error) {
	c, err := n.connect()
	if err != nil {
		return Health{}, err
	}
	defer c.http.CloseIdleConnections()
	var node struct {
		Status struct {
			NodeInfo struct {
				BootID string `json:"bootID"`
			} `json:"nodeInfo"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/nodes/"+url.PathEscape(c.node), nil, &node); err != nil {
		return Health{}, err
	}
	var lease struct {
		Spec struct {
			RenewTime time.Time `json:"renewTime"`
			Seconds   int       `json:"leaseDurationSeconds"`
		} `json:"spec"`
	}
	if err := c.do(ctx, http.MethodGet, "/apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/"+url.PathEscape(c.node), nil, &lease); err != nil {
		return Health{}, err
	}
	if lease.Spec.RenewTime.IsZero() || lease.Spec.Seconds <= 0 {
		return Health{}, errors.New("the Lease of the Node has no renewal")
	}
	h := Health{BootID: node.Status.NodeInfo.BootID, Lease: lease.Spec.RenewTime, LeaseDuration: time.Duration(lease.Spec.Seconds) * time.Second}
	for _, cond := range node.Status.Conditions {
		h.Ready = h.Ready || cond.Type == "Ready" && cond.Status == "True"
	}
	return h, nil
}

// Report implements Node.
func (n *KubeletNode) Report(ctx context.Context, r Report) error {
	c, err := n.connect()
	if err != nil {
		return err
	}
	defer c.http.CloseIdleConnections()
	value, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode the report: %w", err)
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{Annotation: string(value)}}})
	if err != nil {
		return fmt.Errorf("encode the patch: %w", err)
	}
	return c.do(ctx, http.MethodPatch, "/api/v1/nodes/"+url.PathEscape(c.node), patch, nil)
}

// pemOf returns the decoded data, or else the content of the file. A relative
// path counts from the kubeconfig.
func (n *KubeletNode) pemOf(data, file string) ([]byte, error) {
	if data != "" {
		out, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, errors.New("not valid base64")
		}
		return out, nil
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(filepath.Dir(n.Kubeconfig), file)
	}
	out, err := os.ReadFile(file) //nolint:gosec // the path is from the kubeconfig of the kubelet
	if err != nil {
		return nil, fmt.Errorf("read the file in the kubeconfig: %w", err)
	}
	return out, nil
}

type apiClient struct {
	http   *http.Client
	server string
	node   string
}

func (n *KubeletNode) connect() (*apiClient, error) {
	data, err := os.ReadFile(n.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("read the kubeconfig of the kubelet: %w", err)
	}
	var cfg kubeconfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		// The error of the parser can quote the file.
		return nil, errors.New("the kubeconfig of the kubelet is not valid YAML")
	}
	if len(cfg.Clusters) != 1 || len(cfg.Users) != 1 {
		return nil, errors.New("the kubeconfig of the kubelet does not have exactly one cluster and one user")
	}
	cluster, user := cfg.Clusters[0].Cluster, cfg.Users[0].User
	server, err := url.Parse(cluster.Server)
	if err != nil || server.Scheme != "https" || server.Host == "" {
		return nil, errors.New("the kubeconfig of the kubelet has no valid https server")
	}
	// Kubernetes does not use these, and the errors of a request would show them.
	server.User, server.RawQuery, server.Fragment = nil, "", ""
	ca, err := n.pemOf(cluster.CAB64, cluster.CA)
	if err != nil {
		return nil, fmt.Errorf("certificate authority: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the kubeconfig of the kubelet has no certificate authority")
	}
	certPEM, err := n.pemOf(user.CertB64, user.Cert)
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	keyPEM, err := n.pemOf(user.KeyB64, user.Key)
	if err != nil {
		return nil, fmt.Errorf("client key: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("client certificate of the kubelet: %w", err)
	}
	name, ok := strings.CutPrefix(cert.Leaf.Subject.CommonName, "system:node:")
	if !ok || name == "" {
		return nil, errors.New("the client certificate of the kubelet is not the one of a node")
	}
	return &apiClient{node: name, server: strings.TrimSuffix(server.String(), "/"), http: &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: cluster.Name, Certificates: []tls.Certificate{cert},
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *apiClient) do(ctx context.Context, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("request to the API server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(out); err != nil {
		return fmt.Errorf("decode the answer to %s %s: %w", method, path, err)
	}
	return nil
}
