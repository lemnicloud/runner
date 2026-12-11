package agent

import (
	"reflect"
	"testing"

	"angelcloud/backend/api"
)

func TestTreesToPromoteForDrops(t *testing.T) {
	drops := []api.RepoDrop{
		{ID: "old1", NamespaceID: "ns1", ServiceID: "svc1"},
		{ID: "old2", NamespaceID: "ns1", ServiceID: "svc2"},
	}
	repos := []api.Repo{
		{NamespaceID: "ns1", ServiceID: "svc1", TreeID: "r1"},
		{NamespaceID: "ns1", ServiceID: "svc2"},               // application: no checkout
		{NamespaceID: "ns1", ServiceID: "svc3", TreeID: "r3"}, // no drop for this service
	}
	cells := []api.Cell{
		{NamespaceID: "ns1", ServiceID: "svc2", TreeID: "r2"},
		{NamespaceID: "ns1", ServiceID: "svc1", TreeID: "r1"}, // duplicate of the repo
		{NamespaceID: "ns1", ServiceID: "svc4", TreeID: "r4"}, // no drop for this service
	}
	want := []api.Release{
		{ID: "r1", NamespaceID: "ns1", ServiceID: "svc1"},
		{ID: "r2", NamespaceID: "ns1", ServiceID: "svc2"},
	}
	got := treesToPromote(drops, repos, cells)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("treesToPromote() = %+v, want %+v", got, want)
	}
}

func TestBlockedDropsKeyedByNamespaceAndService(t *testing.T) {
	blocked := blockedDrops([]api.Release{
		{ID: "r1", NamespaceID: "ns1", ServiceID: "svc1"},
		{ID: "r2", NamespaceID: "ns1", ServiceID: "svc1"},
	})
	if len(blocked) != 1 || !blocked["ns1\x00svc1"] {
		t.Fatalf("blockedDrops() = %v, want only ns1/svc1", blocked)
	}
	if blockedDrops(nil) == nil || len(blockedDrops(nil)) != 0 {
		t.Fatalf("blockedDrops(nil) = %v, want empty", blockedDrops(nil))
	}
}

func TestTreesToPromoteWithoutDropsOrTrees(t *testing.T) {
	if got := treesToPromote(nil, []api.Repo{{NamespaceID: "ns", ServiceID: "svc", TreeID: "r1"}}, nil); len(got) != 0 {
		t.Fatalf("trees promoted without a drop: %+v", got)
	}
	if got := treesToPromote([]api.RepoDrop{{ServiceID: "svc"}}, []api.Repo{{ServiceID: "svc"}}, nil); len(got) != 0 {
		t.Fatalf("empty tree promoted: %+v", got)
	}
}
