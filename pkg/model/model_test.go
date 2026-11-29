package model

import (
	"reflect"
	"testing"
)

func TestLabelUseUses(t *testing.T) {
	cases := []struct {
		name string
		use  LabelUse
		lbl  string
		want bool
	}{
		{"explicit", LabelUse{Labels: []string{"route"}}, "route", true},
		{"not listed", LabelUse{Labels: []string{"route"}}, "pod", false},
		{"all", LabelUse{All: true}, "pod", true},
		{"all except", LabelUse{All: true, Except: []string{"pod"}}, "pod", false},
		{"all except but explicit", LabelUse{All: true, Except: []string{"pod"}, Labels: []string{"pod"}}, "pod", true},
	}
	for _, c := range cases {
		if got := c.use.Uses(c.lbl); got != c.want {
			t.Errorf("%s: Uses(%q) = %v, want %v", c.name, c.lbl, got, c.want)
		}
	}
}

func TestLabelUseMerge(t *testing.T) {
	a := LabelUse{Labels: []string{"route"}}
	b := LabelUse{Labels: []string{"code"}}
	got := a.Merge(b)
	if got.All || !reflect.DeepEqual(got.Labels, []string{"code", "route"}) {
		t.Fatalf("merge explicit: %+v", got)
	}

	c := LabelUse{All: true, Except: []string{"pod", "instance"}}
	got = c.Merge(LabelUse{Labels: []string{"pod"}})
	if !got.All || !reflect.DeepEqual(got.Except, []string{"instance"}) {
		t.Fatalf("merge all with explicit: %+v", got)
	}
	if !got.Uses("pod") || got.Uses("instance") {
		t.Fatalf("merged uses wrong: %+v", got)
	}

	d := LabelUse{All: true, Except: []string{"pod"}}
	got = c.Merge(d)
	if !got.All || !reflect.DeepEqual(got.Except, []string{"pod"}) {
		t.Fatalf("merge all/all: %+v", got)
	}
}

func TestFindingIDStable(t *testing.T) {
	a := FindingID(SignalMetric, "foo", Action{Kind: ActionAggregate, Remove: []string{"b", "a"}})
	b := FindingID(SignalMetric, "foo", Action{Kind: ActionAggregate, Remove: []string{"a", "b"}})
	if a != b {
		t.Fatalf("IDs differ for same action: %s vs %s", a, b)
	}
	c := FindingID(SignalMetric, "foo", Action{Kind: ActionDrop})
	if a == c {
		t.Fatalf("different actions share an ID")
	}
	if len(a) != len("WEIR-")+6 {
		t.Fatalf("unexpected ID format %q", a)
	}
}

func TestCoverageComplete(t *testing.T) {
	c := Coverage{Sources: []SourceStatus{{Name: "a", Required: true, OK: true}, {Name: "b", Required: false, OK: false}}}
	if !c.Complete() {
		t.Fatal("optional failure should not make coverage incomplete")
	}
	c.Sources = append(c.Sources, SourceStatus{Name: "c", Required: true, OK: false})
	if c.Complete() {
		t.Fatal("required failure must make coverage incomplete")
	}
}
