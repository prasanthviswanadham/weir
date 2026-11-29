// Package kube is a minimal read-only Kubernetes REST client: list custom
// resources with in-cluster credentials or a kubeconfig. Weir needs only
// get/list, so it avoids the weight of client-go.
package kube

import (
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

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Client lists Kubernetes objects.
type Client struct {
	server    string
	tokenFile string
	token     string
	http      *http.Client
}

// Config selects credentials.
type Config struct {
	// Kubeconfig path; empty means in-cluster, then $KUBECONFIG, then ~/.kube/config.
	Kubeconfig string `yaml:"kubeconfig"`
	Context    string `yaml:"context"`
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	if cfg.Kubeconfig == "" {
		if host := os.Getenv("KUBERNETES_SERVICE_HOST"); host != "" {
			return inCluster(host, os.Getenv("KUBERNETES_SERVICE_PORT"))
		}
		cfg.Kubeconfig = os.Getenv("KUBECONFIG")
		if cfg.Kubeconfig == "" {
			home, _ := os.UserHomeDir()
			cfg.Kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}
	return fromKubeconfig(cfg.Kubeconfig, cfg.Context)
}

func inCluster(host, port string) (*Client, error) {
	ca, err := os.ReadFile(filepath.Join(saDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("in-cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	if port == "" {
		port = "443"
	}
	return &Client{
		server:    "https://" + strings.TrimSpace(host) + ":" + port,
		tokenFile: filepath.Join(saDir, "token"),
		http: &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

type kubeconfig struct {
	CurrentContext string `yaml:"current-context"`
	Contexts       []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
			User    string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Clusters []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server                   string `yaml:"server"`
			CertificateAuthority     string `yaml:"certificate-authority"`
			CertificateAuthorityData string `yaml:"certificate-authority-data"`
			InsecureSkipTLSVerify    bool   `yaml:"insecure-skip-tls-verify"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Users []struct {
		Name string `yaml:"name"`
		User struct {
			Token                 string `yaml:"token"`
			TokenFile             string `yaml:"tokenFile"`
			ClientCertificate     string `yaml:"client-certificate"`
			ClientCertificateData string `yaml:"client-certificate-data"`
			ClientKey             string `yaml:"client-key"`
			ClientKeyData         string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
}

func fromKubeconfig(path, ctxName string) (*Client, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	var kc kubeconfig
	if err := yaml.Unmarshal(raw, &kc); err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	if ctxName == "" {
		ctxName = kc.CurrentContext
	}
	var clusterName, userName string
	for _, c := range kc.Contexts {
		if c.Name == ctxName {
			clusterName, userName = c.Context.Cluster, c.Context.User
		}
	}
	if clusterName == "" {
		return nil, fmt.Errorf("kubeconfig: context %q not found", ctxName)
	}
	c := &Client{}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, cl := range kc.Clusters {
		if cl.Name != clusterName {
			continue
		}
		c.server = strings.TrimRight(cl.Cluster.Server, "/")
		var ca []byte
		switch {
		case cl.Cluster.CertificateAuthorityData != "":
			ca, _ = base64.StdEncoding.DecodeString(cl.Cluster.CertificateAuthorityData)
		case cl.Cluster.CertificateAuthority != "":
			ca, _ = os.ReadFile(cl.Cluster.CertificateAuthority)
		}
		if len(ca) > 0 {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(ca)
			tlsCfg.RootCAs = pool
		}
		tlsCfg.InsecureSkipVerify = cl.Cluster.InsecureSkipTLSVerify // #nosec G402 -- honours the user's kubeconfig
	}
	for _, u := range kc.Users {
		if u.Name != userName {
			continue
		}
		c.token, c.tokenFile = u.User.Token, u.User.TokenFile
		certPEM, keyPEM := decodeOrRead(u.User.ClientCertificateData, u.User.ClientCertificate), decodeOrRead(u.User.ClientKeyData, u.User.ClientKey)
		if len(certPEM) > 0 && len(keyPEM) > 0 {
			cert, err := tls.X509KeyPair(certPEM, keyPEM)
			if err != nil {
				return nil, fmt.Errorf("kubeconfig client cert: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
	}
	if c.server == "" {
		return nil, errors.New("kubeconfig: cluster server not found")
	}
	c.http = &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	return c, nil
}

func decodeOrRead(data, file string) []byte {
	if data != "" {
		b, _ := base64.StdEncoding.DecodeString(data)
		return b
	}
	if file != "" {
		b, _ := os.ReadFile(file)
		return b
	}
	return nil
}

// NewForServer builds a client for tests.
func NewForServer(server string, hc *http.Client) *Client {
	return &Client{server: strings.TrimRight(server, "/"), http: hc}
}

// List returns every object of group/version/resource, across namespaces
// unless namespace is set. A missing CRD returns nil, nil.
func (c *Client) List(ctx context.Context, group, version, resource, namespace string) ([]map[string]any, error) {
	base := "/apis/" + group + "/" + version
	if group == "" {
		base = "/api/" + version
	}
	if namespace != "" {
		base += "/namespaces/" + url.PathEscape(namespace)
	}
	path := base + "/" + resource
	var out []map[string]any
	cont := ""
	for {
		q := url.Values{}
		q.Set("limit", "500")
		if cont != "" {
			q.Set("continue", cont)
		}
		var list struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []map[string]any `json:"items"`
		}
		code, err := c.get(ctx, path+"?"+q.Encode(), &list)
		if code == http.StatusNotFound {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, list.Items...)
		if list.Metadata.Continue == "" {
			return out, nil
		}
		cont = list.Metadata.Continue
	}
}

func (c *Client) get(ctx context.Context, path string, v any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.server+path, nil)
	if err != nil {
		return 0, err
	}
	tok := c.token
	if c.tokenFile != "" {
		b, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return 0, err
		}
		tok = strings.TrimSpace(string(b))
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := string(body)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return resp.StatusCode, fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, msg)
	}
	return resp.StatusCode, json.Unmarshal(body, v)
}
