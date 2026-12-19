package config

// Tests for the YAML merge/alias cycle guards (§4.2). A self-referential merge
// is rejected by the decoder, and the loader must not walk the unusable node
// tree afterwards: the alias points back at the mapping that contains it, so an
// unbounded walk recurses until the process dies.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestCyclicMergeIsRejectedWithoutWalkingTheTree pins the reload behaviour: a
// file whose merge key aliases its own mapping is a structural error, and Load
// returns rather than walking the cyclic node tree for attribution. The load
// runs in a goroutine with a timeout so a regression fails the test instead of
// hanging the suite.
func TestCyclicMergeIsRejectedWithoutWalkingTheTree(t *testing.T) {
	const src = "risu: &a\n  <<: *a\n"
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	type result struct {
		cfg   *Config
		diags Diagnostics
	}
	done := make(chan result, 1)
	go func() {
		cfg, diags := Load(path, Options{})
		done <- result{cfg: cfg, diags: diags}
	}()

	select {
	case got := <-done:
		if got.cfg != nil {
			t.Fatal("Config must be nil for a cyclic YAML merge (§4.2)")
		}
		d := findDiagnostic(t, got.diags.Errors, ErrInvalidValue)
		if !strings.Contains(d.Message, "invalid YAML") {
			t.Errorf("message = %q, want a YAML syntax error", d.Message)
		}
		// yaml.v3 reports this failure without a line, so the fixed reason and
		// the file are the whole location (unchanged error reporting).
		if d.File != path {
			t.Errorf("File = %q, want %q", d.File, path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Load did not return: the cyclic merge was walked")
	}
}

// TestKeyNodesDeepValidMergeChain pins that cycle detection, not a depth cap, is
// what bounds the walk: a valid merge chain far deeper than the old fixed limit
// still yields the inherited key and the node that actually wrote its value.
func TestKeyNodesDeepValidMergeChain(t *testing.T) {
	value := &yaml.Node{Kind: yaml.ScalarNode, Value: "UTC"}
	node := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "timezone"}, value,
	}}
	for i := 0; i < 1500; i++ {
		mergeKey := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!merge", Value: "<<"}
		alias := &yaml.Node{Kind: yaml.AliasNode, Alias: node}
		node = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{mergeKey, alias}}
	}

	got := keyNodes(node)
	if got["timezone"] != value {
		t.Errorf("keyNodes lost the inherited key: timezone = %p, want %p", got["timezone"], value)
	}
}

// TestKeyNodesBoundsSelfReferentialAlias pins cycle detection: a hand-built
// alias cycle passed straight to keyNodes returns immediately instead of
// recursing without end.
func TestKeyNodesBoundsSelfReferentialAlias(t *testing.T) {
	mapping := &yaml.Node{Kind: yaml.MappingNode}
	mergeKey := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!merge", Value: "<<"}
	alias := &yaml.Node{Kind: yaml.AliasNode, Alias: mapping}
	mapping.Content = []*yaml.Node{mergeKey, alias}

	done := make(chan map[string]*yaml.Node, 1)
	go func() { done <- keyNodes(mapping) }()

	select {
	case got := <-done:
		if len(got) != 0 {
			t.Errorf("keyNodes = %v, want no keys from a self-referential merge", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("keyNodes did not return: a self-referential alias was walked without bound")
	}
}
