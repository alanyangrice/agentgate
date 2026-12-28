package core_test

import (
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/core"
)

// A cloud's name ends up in file names and metric labels, so only short
// names of lower-case letters, digits and dashes are taken.
func TestParseCloudName(t *testing.T) {
	for _, ok := range []string{"aws", "azure", "azure-eastus", "us-east-2", strings.Repeat("a", 32)} {
		if got, err := core.ParseCloudName(ok); err != nil || string(got) != ok {
			t.Errorf("ParseCloudName(%q) = %q, %v; want the name as given", ok, got, err)
		}
	}
	for _, bad := range []string{"", "AWS", "azure east", "a/b", "../x", "aws_1", "a.b", strings.Repeat("a", 33)} {
		if got, err := core.ParseCloudName(bad); err == nil {
			t.Errorf("ParseCloudName(%q) = %q, want an error", bad, got)
		}
	}
}
