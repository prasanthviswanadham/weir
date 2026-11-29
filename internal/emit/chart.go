package emitters

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// chartRef names a Helm chart in an HTTP chart repository.
type chartRef struct {
	Repo, Name, Version string
}

func (c chartRef) String() string { return c.Name + " " + c.Version }

// chartValues are a chart's default values, with its subcharts' defaults.
type chartValues struct {
	label     string
	root      *yaml.Node
	subcharts map[string]*yaml.Node
}

// defaultList returns the chart's default entries for a values path as
// YAML lines, or nil when the chart sets none.
func (cv *chartValues) defaultList(parts []string) ([]string, error) {
	n, found := lookup(cv.root, parts)
	if !found && len(parts) > 1 {
		if sub := cv.subcharts[parts[0]]; sub != nil {
			n, found = lookup(sub, parts[1:])
		}
	}
	if !found || n == nil || n.Kind != yaml.SequenceNode || len(n.Content) == 0 {
		return nil, nil
	}
	clean := *n
	clearComments(&clean)
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(&clean); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return strings.Split(strings.TrimRight(b.String(), "\n"), "\n"), nil
}

func lookup(n *yaml.Node, parts []string) (*yaml.Node, bool) {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	for _, p := range parts {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil, false
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == p {
				next = n.Content[i+1]
				break
			}
		}
		if next == nil {
			return nil, false
		}
		n = next
	}
	return n, true
}

func clearComments(n *yaml.Node) {
	n.HeadComment, n.LineComment, n.FootComment = "", "", ""
	for i, c := range n.Content {
		cp := *c
		clearComments(&cp)
		n.Content[i] = &cp
	}
}

func parseValues(label string, data []byte) (*chartValues, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("chart values: %w", err)
	}
	return &chartValues{label: label, root: &root, subcharts: map[string]*yaml.Node{}}, nil
}

// parseChartArchive reads values.yaml and each subchart's values.yaml from
// a packaged chart. Subcharts may be directories or nested archives.
func parseChartArchive(label string, data []byte) (*chartValues, error) {
	files, err := untar(data)
	if err != nil {
		return nil, err
	}
	var cv *chartValues
	for name, body := range files {
		parts := strings.Split(name, "/")
		if len(parts) == 2 && parts[1] == "values.yaml" {
			if cv, err = parseValues(label, body); err != nil {
				return nil, err
			}
		}
	}
	if cv == nil {
		return nil, fmt.Errorf("chart archive has no values.yaml")
	}
	for name, body := range files {
		parts := strings.Split(name, "/")
		// <chart>/charts/<sub>/values.yaml
		if len(parts) == 4 && parts[1] == "charts" && parts[3] == "values.yaml" {
			var n yaml.Node
			if yaml.Unmarshal(body, &n) == nil {
				cv.subcharts[parts[2]] = &n
			}
		}
		// <chart>/charts/<sub>-<version>.tgz
		if len(parts) == 3 && parts[1] == "charts" && strings.HasSuffix(parts[2], ".tgz") {
			sub, err := untar(body)
			if err != nil {
				continue
			}
			for sn, sb := range sub {
				sp := strings.Split(sn, "/")
				if len(sp) == 2 && sp[1] == "values.yaml" {
					var n yaml.Node
					if yaml.Unmarshal(sb, &n) == nil {
						cv.subcharts[sp[0]] = &n
					}
				}
			}
		}
	}
	return cv, nil
}

const maxChartBytes = 64 << 20

func untar(data []byte) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(h.Name)
		if !strings.HasSuffix(name, "values.yaml") && !strings.HasSuffix(name, ".tgz") {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxChartBytes))
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
}

// fetchChart downloads a chart from an HTTP chart repository.
func fetchChart(ctx context.Context, client *http.Client, ref chartRef) (*chartValues, error) {
	if strings.HasPrefix(ref.Repo, "oci://") {
		return nil, fmt.Errorf("OCI chart repositories are not supported; set output.options.chartValues to the chart's values.yaml (helm show values)")
	}
	base := strings.TrimRight(ref.Repo, "/") + "/"
	idx, err := get(ctx, client, base+"index.yaml")
	if err != nil {
		return nil, err
	}
	var index struct {
		Entries map[string][]struct {
			Version string   `yaml:"version"`
			URLs    []string `yaml:"urls"`
		} `yaml:"entries"`
	}
	if err := yaml.Unmarshal(idx, &index); err != nil {
		return nil, fmt.Errorf("%sindex.yaml: %w", base, err)
	}
	var chartURL string
	for _, e := range index.Entries[ref.Name] {
		if (e.Version == ref.Version || e.Version == strings.TrimPrefix(ref.Version, "v")) && len(e.URLs) > 0 {
			chartURL = e.URLs[0]
			break
		}
	}
	if chartURL == "" {
		return nil, fmt.Errorf("chart %s not found in %s", ref, ref.Repo)
	}
	bu, _ := url.Parse(base)
	u, err := bu.Parse(chartURL)
	if err != nil {
		return nil, err
	}
	data, err := get(ctx, client, u.String())
	if err != nil {
		return nil, err
	}
	return parseChartArchive(ref.String(), data)
}

func get(ctx context.Context, client *http.Client, u string) ([]byte, error) {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4*maxChartBytes))
}

// detectChart reads the chart of an Argo CD Application (spec.source
// repoURL, chart, targetRevision) from a file. Templated values are
// skipped.
func detectChart(lines []string) (chartRef, bool) {
	var ref chartRef
	for _, l := range scanYAML(lines) {
		if l.kind != lineKey || strings.Contains(l.value, "{{") {
			continue
		}
		v := unquote(l.value)
		switch l.key {
		case "repoURL":
			if ref.Repo == "" {
				ref.Repo = v
			}
		case "chart":
			if ref.Name == "" {
				ref.Name = v
			}
		case "targetRevision":
			if ref.Version == "" {
				ref.Version = v
			}
		}
	}
	return ref, ref.Repo != "" && ref.Name != "" && ref.Version != ""
}
