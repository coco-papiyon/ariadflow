package config

import (
	"strings"
	"testing"
)

func TestWorkflowPathRejectsWindowsDeviceNames(t *testing.T) {
	for _, name := range []string{"NUL.yaml", "good/AUX", "COM1/flow.yaml", "workflows/space . /run.yaml"} {
		t.Run(name, func(t *testing.T) {
			data := strings.Replace(validYAML, ".conductor/build.yaml", name, 1)
			if _, err := Parse("poller.yaml", data); err == nil || !strings.Contains(err.Error(), "path") {
				t.Fatalf("accepted unrepresentable Windows workflow path %q: %v", name, err)
			}
		})
	}
}
