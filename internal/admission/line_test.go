package admission_test

import (
	"testing"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/admission/admissiontest"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

func TestMemoryConformance(t *testing.T) {
	admissiontest.Run(t, func(_ *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		return admission.NewMemory(registry.Static(servers), p)
	})
}
