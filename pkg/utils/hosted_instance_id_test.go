package utils

import (
	"testing"
)

func TestHostedInstanceID(t *testing.T) {
	// The ID is part of resource names on hosting clusters, it must never change for the same input.
	if id := HostedInstanceID("cluster1", "helloworld"); id != "6cbf938e779b15dba983" {
		t.Errorf("unexpected ID %q", id)
	}

	seen := map[string][2]string{}
	for _, pair := range [][2]string{
		{"cluster1", "helloworld"},
		{"cluster2", "helloworld"},
		{"cluster1", "helloworld2"},
		{"helloworld", "cluster1"},
		// the same concatenation
		{"a", "bc"},
		{"ab", "c"},
	} {
		id := HostedInstanceID(pair[0], pair[1])
		if other, ok := seen[id]; ok {
			t.Errorf("%v and %v have the same ID %q", pair, other, id)
		}
		seen[id] = pair
	}
}
