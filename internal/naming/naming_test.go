package naming

import (
	"reflect"
	"testing"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

func TestCandidates(t *testing.T) {
	cases := map[string][]string{
		"http_server_request_duration_seconds": {"http_server_request_duration_seconds", "http.server.request.duration", "http_server_request_duration"},
		"http_requests_total":                  {"http_requests_total", "http_requests", "http.requests"},
		"up":                                   {"up"},
		"node_memory_bytes_total":              {"node_memory_bytes_total", "node_memory_bytes", "node.memory", "node_memory"},
	}
	for in, want := range cases {
		got := Candidates(&model.Item{Name: in})
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Candidates(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestResolveAmbiguity(t *testing.T) {
	a := &model.Item{Name: "foo_total"}
	b := &model.Item{Name: "foo"}
	c := &model.Item{Name: "bar_seconds"}
	Resolve([]*model.Item{a, b, c})
	if !a.NameAmbiguous || !b.NameAmbiguous {
		t.Fatal("foo_total and foo share candidate foo")
	}
	if c.NameAmbiguous {
		t.Fatal("bar_seconds is unique")
	}
}

func TestLabelCandidates(t *testing.T) {
	if got := LabelCandidates("http_route"); !reflect.DeepEqual(got, []string{"http_route", "http.route"}) {
		t.Fatal(got)
	}
	if got := LabelCandidates("route"); !reflect.DeepEqual(got, []string{"route"}) {
		t.Fatal(got)
	}
}
