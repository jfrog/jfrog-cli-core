package visibility

import (
	"encoding/json"
	"testing"

	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	testsutils "github.com/jfrog/jfrog-client-go/utils/tests"
	"github.com/stretchr/testify/assert"
)

func TestCreateCommandsCountMetric(t *testing.T) {
	// Set environment variables for the test using SetEnvWithCallbackAndAssert
	envVars := map[string]string{
		coreutils.CIJobID:          "job123",
		coreutils.CIRunID:          "run456",
		coreutils.CIVcsUrl:         "test-repo",
		coreutils.OidcProviderType: "GitHub",
		"JFROG_CLI_USAGE_GH_TOKEN_FOR_CODE_SCANNING_ALERTS_PROVIDED": "TRUE",
	}
	cleanupFuncs := []func(){}
	for key, value := range envVars {
		cleanup := testsutils.SetEnvWithCallbackAndAssert(t, key, value)
		cleanupFuncs = append(cleanupFuncs, cleanup)
	}
	defer func() {
		for _, cleanup := range cleanupFuncs {
			cleanup()
		}
	}()

	commandName := "testCommand"
	metric := NewCommandsCountMetric(commandName)
	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)

	// Define the expected JSON structure
	expectedJSON := `{
		"value": 1,
		"metrics_name": "jfcli_commands_count",
		"labels": {
			"product_id": "` + coreutils.GetCliUserAgentName() + `",
			"product_version": "` + coreutils.GetCliUserAgentVersion() + `",
			"feature_id": "testCommand",
			"provider_type": "GitHub",
			"job_id": "job123",
			"run_id": "run456",
			"git_repo": "test-repo",
			"gh_token_for_code_scanning_alerts_provided": "TRUE",
			"flags": "",
			"platform": "",
			"architecture": "",
			"is_ci": "",
			"is_container": ""
		}
	}`

	// Compare the generated JSON to the expected JSON
	assert.JSONEq(t, expectedJSON, string(metricJSON))
}

func TestNewCommandsCountMetricWithEnhancedData(t *testing.T) {
	commandName := "enhanced-test-command"

	metricsData := &MetricsData{
		Flags:         []string{"verbose", "recursive", "threads"},
		Platform:      "linux",
		Architecture:  "amd64",
		IsCI:          true,
		CISystem:      "github_actions",
		IsContainer:   false,
		IsAgent:       true,
		Agent:         "cursor",
		Client:        "vscode",
		Model:         "opus-4.7",
		IsInteractive: false,
	}

	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	assert.Equal(t, 1, metric.Value)
	assert.Equal(t, "jfcli_commands_count", metric.Name)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	assert.Equal(t, coreutils.GetCliUserAgentName(), labels.ProductID)
	assert.Equal(t, commandName, labels.FeatureID)

	assert.Equal(t, "recursive,threads,verbose", labels.Flags)
	assert.Equal(t, "linux", labels.Platform)
	assert.Equal(t, "amd64", labels.Architecture)
	assert.Equal(t, "true", labels.IsCI)
	assert.Equal(t, "github_actions", labels.CISystem)
	assert.Equal(t, "false", labels.IsContainer)
	assert.Equal(t, "true", labels.IsAgent)
	assert.Equal(t, "cursor", labels.Agent)
	assert.Equal(t, "vscode", labels.Client)
	assert.Equal(t, "opus-4.7", labels.Model)
	assert.Equal(t, "false", labels.IsInteractive)
}

func TestNewCommandsCountMetricWithNilEnhancedData(t *testing.T) {
	commandName := "nil-enhanced-test-command"

	metric := NewCommandsCountMetricWithEnhancedData(commandName, nil)

	// Verify basic metric structure
	assert.Equal(t, 1, metric.Value)
	assert.Equal(t, "jfcli_commands_count", metric.Name)

	// Verify labels
	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	// Verify basic fields are still set
	assert.Equal(t, commandName, labels.FeatureID)

	// Verify enhanced fields are empty/default
	assert.Empty(t, labels.Flags)
	assert.Empty(t, labels.Platform)
	assert.Empty(t, labels.Architecture)
	assert.Empty(t, labels.IsCI)
	assert.Empty(t, labels.CISystem)
	assert.Empty(t, labels.IsContainer)
	assert.Empty(t, labels.IsAgent)
	assert.Empty(t, labels.Agent)
	assert.Empty(t, labels.IsInteractive)
}

func TestNewCommandsCountMetricWithAgentContext(t *testing.T) {
	commandName := "rt_download"

	metricsData := &MetricsData{
		IsAgent:       true,
		Agent:         "cursor",
		IsInteractive: true,
	}

	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	assert.Equal(t, "true", labels.IsAgent)
	assert.Equal(t, "cursor", labels.Agent)
	assert.Equal(t, "true", labels.IsInteractive)

	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)
	assert.Contains(t, string(metricJSON), `"is_agent":"true"`)
	assert.Contains(t, string(metricJSON), `"agent":"cursor"`)
	assert.Contains(t, string(metricJSON), `"is_interactive":"true"`)
}

func TestNewCommandsCountMetricWithoutAgentContext(t *testing.T) {
	commandName := "rt_upload"

	metricsData := &MetricsData{
		IsAgent:       false,
		IsInteractive: false,
	}

	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	assert.Equal(t, "false", labels.IsAgent)
	assert.Empty(t, labels.Agent)
	assert.Equal(t, "false", labels.IsInteractive)

	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)
	assert.Contains(t, string(metricJSON), `"is_agent":"false"`)
	assert.Contains(t, string(metricJSON), `"is_interactive":"false"`)
	assert.NotContains(t, string(metricJSON), `"agent":`)
}

func TestMetricsDataStructure(t *testing.T) {
	data := &MetricsData{
		Flags:        []string{"flag1", "flag2"},
		Platform:     "windows",
		Architecture: "arm64",
		IsCI:         false,
		CISystem:     "",
		IsContainer:  true,
	}

	// Verify all fields are accessible
	assert.Len(t, data.Flags, 2)
	assert.Equal(t, "flag1", data.Flags[0])
	assert.Equal(t, "windows", data.Platform)
	assert.Equal(t, "arm64", data.Architecture)
	assert.False(t, data.IsCI)
	assert.Empty(t, data.CISystem)
	assert.True(t, data.IsContainer)
}

func TestCommandsCountLabelsJSONSerialization(t *testing.T) {
	metricsData := &MetricsData{
		Flags:        []string{"recursive", "dry-run"},
		Platform:     "darwin",
		Architecture: "arm64",
		IsCI:         true,
		CISystem:     "github_actions",
		IsContainer:  false,
	}

	commandName := "test-upload"
	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)

	assert.Contains(t, string(metricJSON), `"flags":"dry-run,recursive"`)
	assert.Contains(t, string(metricJSON), `"platform":"darwin"`)
	assert.Contains(t, string(metricJSON), `"architecture":"arm64"`)
	assert.Contains(t, string(metricJSON), `"is_ci":"true"`)
	assert.Contains(t, string(metricJSON), `"ci_system":"github_actions"`)
	assert.Contains(t, string(metricJSON), `"is_container":"false"`)
}

func TestEnhancedMetricsEnvironmentIntegration(t *testing.T) {
	// Set environment variables for the test
	envVars := map[string]string{
		coreutils.CIJobID:  "test-job-123",
		coreutils.CIRunID:  "test-run-456",
		coreutils.CIVcsUrl: "owner/repo",
	}
	cleanupFuncs := []func(){}
	for key, value := range envVars {
		cleanup := testsutils.SetEnvWithCallbackAndAssert(t, key, value)
		cleanupFuncs = append(cleanupFuncs, cleanup)
	}
	defer func() {
		for _, cleanup := range cleanupFuncs {
			cleanup()
		}
	}()

	metricsData := &MetricsData{
		Flags:        []string{"threads", "retry"},
		Platform:     "linux",
		Architecture: "amd64",
		IsCI:         true,
		CISystem:     "jenkins",
		IsContainer:  true,
	}

	commandName := "env-test-command"
	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	assert.Equal(t, "test-job-123", labels.JobID)
	assert.Equal(t, "test-run-456", labels.RunID)
	assert.Equal(t, "owner/repo", labels.GitRepo)

	assert.Equal(t, "retry,threads", labels.Flags)
	assert.Equal(t, "linux", labels.Platform)
	assert.Equal(t, "amd64", labels.Architecture)
	assert.Equal(t, "true", labels.IsCI)
	assert.Equal(t, "jenkins", labels.CISystem)
	assert.Equal(t, "true", labels.IsContainer)
}

func TestNewCommandsCountMetricWithPackageAlias(t *testing.T) {
	commandName := "npm_install"

	metricsData := &MetricsData{
		Flags:          []string{"save-dev"},
		PackageAlias:   true,
		PackageManager: "npm",
	}

	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	assert.Equal(t, "true", labels.PackageAlias)
	assert.Equal(t, "npm", labels.PackageManager)

	// Verify JSON serialization contains the new fields
	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)
	assert.Contains(t, string(metricJSON), `"package_alias":"true"`)
	assert.Contains(t, string(metricJSON), `"package_manager":"npm"`)
}

func TestNewCommandsCountMetricWithoutPackageAlias(t *testing.T) {
	commandName := "rt_upload"

	metricsData := &MetricsData{
		Flags:        []string{"recursive"},
		PackageAlias: false,
	}

	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")

	// When PackageAlias is false, labels should be empty (omitempty)
	assert.Empty(t, labels.PackageAlias)
	assert.Empty(t, labels.PackageManager)

	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)
	assert.NotContains(t, string(metricJSON), `"package_alias"`)
	assert.NotContains(t, string(metricJSON), `"package_manager"`)
}

// TestNewCommandsCountMetric_PackageManagerWithoutAlias verifies that
// package_manager is emitted for direct (non-alias) buildtool invocations
// while package_alias remains absent from the wire payload.
func TestNewCommandsCountMetric_PackageManagerWithoutAlias(t *testing.T) {
	commandName := "npm_install"

	metricsData := &MetricsData{
		Flags:          []string{"save-dev"},
		PackageAlias:   false,
		PackageManager: "npm",
	}

	metric := NewCommandsCountMetricWithEnhancedData(commandName, metricsData)

	labels, ok := metric.Labels.(*commandsCountLabels)
	assert.True(t, ok, "Expected labels to be of type commandsCountLabels")
	assert.Empty(t, labels.PackageAlias)
	assert.Equal(t, "npm", labels.PackageManager)

	metricJSON, err := json.Marshal(metric)
	assert.NoError(t, err)
	assert.NotContains(t, string(metricJSON), `"package_alias"`)
	assert.Contains(t, string(metricJSON), `"package_manager":"npm"`)
}

func TestCommandsCountMetricAuthTypeLabel(t *testing.T) {
	testCases := []struct {
		name        string
		metricsData *MetricsData
		authType    string
		expected    string
	}{
		{name: "auth type set", metricsData: &MetricsData{}, authType: "reference_token", expected: `"auth_type":"reference_token"`},
		// Commands that do not collect metrics still report the auth type.
		{name: "auth type set, no enhanced data", metricsData: nil, authType: "password", expected: `"auth_type":"password"`},
		{name: "no auth type", metricsData: &MetricsData{}, authType: "", expected: ""},
		{name: "no auth type, no enhanced data", metricsData: nil, authType: "", expected: ""},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			metricJSON, err := json.Marshal(NewCommandsCountMetricWithAuthType("auth-type-test-command", testCase.metricsData, testCase.authType))
			assert.NoError(t, err)
			if testCase.expected == "" {
				// An unknown auth type is left out rather than sent empty.
				assert.NotContains(t, string(metricJSON), "auth_type")
				return
			}
			assert.Contains(t, string(metricJSON), testCase.expected)
		})
	}
}
