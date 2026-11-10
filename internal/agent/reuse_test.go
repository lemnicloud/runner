package agent

import (
	"testing"

	"angelcloud/backend/api"
)

func TestReuseCheckout(t *testing.T) {
	rel := api.Release{ReuseCommit: "abc", ReuseTree: "tree1"}
	if !reuseCheckout("abc", rel, true) {
		t.Fatal("same commit with the tree present should reuse")
	}
	if reuseCheckout("other", rel, true) {
		t.Fatal("a different commit should build")
	}
	if reuseCheckout("abc", rel, false) {
		t.Fatal("a missing tree should build")
	}
	rel.ReuseTree = ""
	if reuseCheckout("abc", rel, true) {
		t.Fatal("a release without a tree id should build")
	}
	rel.ReuseTree = "tree1"
	rel.ReuseCommit = ""
	if reuseCheckout("abc", rel, true) {
		t.Fatal("a release without a reuse commit should build")
	}
}
