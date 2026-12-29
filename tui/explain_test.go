package tui //nolint:testpackage // testing internal explain rendering

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestExplainLines_WrapsError(t *testing.T) {
	t.Parallel()

	const message = "EXPLAIN ANALYZE refused: it would run this statement. Use plain EXPLAIN to see the plan"
	m := Model{width: 40, explainErr: status.Error(codes.Internal, message)}

	lines := m.explainLines()
	for _, line := range lines {
		if len(line) > 36 {
			t.Errorf("line %q is wider than the view", line)
		}
	}
	if got, want := strings.Join(lines, " "), "Error: "+message; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
