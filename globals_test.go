package evergreen

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestActivationMechanism(t *testing.T) {
	for testName, tc := range map[string]struct {
		caller   string
		expected string
	}{
		"SystemActivatorIsAutomated": {
			caller:   ElapsedBuildActivator,
			expected: AutomatedMechanismPrefix + "elapsed_build_activator",
		},
		"StepbackIsAutomated": {
			caller:   StepbackTaskActivator,
			expected: AutomatedMechanismPrefix + "stepback",
		},
		"AutoRestartIsAutomated": {
			caller:   AutoRestartActivator,
			expected: AutomatedMechanismPrefix + "automatic_restart",
		},
		"ReservedUserIsAutomated": {
			caller:   GithubPatchUser,
			expected: AutomatedMechanismPrefix + "github_pull_request",
		},
		"UsernameIsHuman": {
			caller:   "jdoe",
			expected: "jdoe",
		},
		"UsernameCollidingWithTokenIsDoublePrefixed": {
			caller:   "evergreen_stepback",
			expected: AutomatedMechanismPrefix + "evergreen_stepback",
		},
	} {
		t.Run(testName, func(t *testing.T) {
			assert.Equal(t, tc.expected, ActivationMechanism(tc.caller))
		})
	}
}
