package lab

import (
	"fmt"
	"strings"
	"testing"

	ateapi "github.com/giantswarm/agentlab/internal/kagent/gen/api/ateapi/v1"
)

// Every container of every ActorTemplate keeps actorEnvReserve variables free;
// one that does not is named with its variables.
func TestActorEnvBudget(t *testing.T) {
	template := func(name string, counts ...int) *ateapi.ActorTemplate {
		at := &ateapi.ActorTemplate{Metadata: &ateapi.ResourceMetadata{Name: name}}
		for i, n := range counts {
			c := &ateapi.Container{Name: fmt.Sprintf("c%d", i)}
			for j := range n {
				c.Env = append(c.Env, &ateapi.EnvVar{Name: fmt.Sprintf("VAR_%d", j)})
			}
			at.Containers = append(at.Containers, c)
		}
		return at
	}
	for _, c := range []struct {
		name      string
		templates []*ateapi.ActorTemplate
		want      string
		over      []string
	}{
		{"case 0: within the budget", []*ateapi.ActorTemplate{template("a-1", 28, 0), template("a-2", 30)}, "a-1/c0 28, a-1/c1 0, a-2/c0 30", nil},
		{"case 1: into the reserve", []*ateapi.ActorTemplate{template("a-1", 31)}, "", []string{"a-1, container c0: 31", "VAR_30"}},
		{"case 2: the second template's second container", []*ateapi.ActorTemplate{template("a-1", 5), template("a-2", 5, 32)}, "", []string{"a-2, container c1: 32"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := actorEnvBudget(c.templates)
			if (err != nil) != (len(c.over) > 0) || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
			for _, part := range c.over {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the error does not name %q: %v", part, err)
				}
			}
		})
	}
}
