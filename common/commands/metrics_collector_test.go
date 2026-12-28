package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/usage/visibility"
)

// ClearAllMetrics clears all stored metrics
func ClearAllMetrics() {
	globalMetricsCollector.mu.Lock()
	defer globalMetricsCollector.mu.Unlock()
	globalMetricsCollector.metricsData = make(map[string]*MetricsData)
}

func TestCollectMetrics(t *testing.T) {
	// Clear any existing metrics
	globalMetricsCollector.mu.Lock()
	globalMetricsCollector.metricsData = make(map[string]*MetricsData)
	globalMetricsCollector.mu.Unlock()

	tests := []struct {
		name        string
		commandName string
		flags       []string
		expected    *MetricsData
	}{
		{
			name:        "Single flag",
			commandName: "test-command",
			flags:       []string{"verbose"},
			expected: &MetricsData{
				Flags:        []string{"verbose"},
				Platform:     runtime.GOOS,
				Architecture: runtime.GOARCH,
				IsCI:         detectCISystem() != "",
				CISystem: func() string {
					ci := detectCISystem()
					if ci == "" {
						return ""
					} else {
						return ci
					}
				}(),
				IsContainer: isRunningInContainer(),
			},
		},
		{
			name:        "Multiple flags",
			commandName: "upload-command",
			flags:       []string{"recursive", "threads", "dry-run"},
			expected: &MetricsData{
				Flags:        []string{"recursive", "threads", "dry-run"},
				Platform:     runtime.GOOS,
				Architecture: runtime.GOARCH,
				IsCI:         detectCISystem() != "",
				CISystem: func() string {
					ci := detectCISystem()
					if ci == "" {
						return ""
					} else {
						return ci
					}
				}(),
				IsContainer: isRunningInContainer(),
			},
		},
		{
			name:        "No flags",
			commandName: "simple-command",
			flags:       []string{},
			expected: &MetricsData{
				Flags:        []string{},
				Platform:     runtime.GOOS,
				Architecture: runtime.GOARCH,
				IsCI:         detectCISystem() != "",
				CISystem: func() string {
					ci := detectCISystem()
					if ci == "" {
						return ""
					} else {
						return ci
					}
				}(),
				IsContainer: isRunningInContainer(),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Collect metrics
			CollectMetrics(tt.commandName, tt.flags)

			// Retrieve metrics
			metrics := GetCollectedMetrics(tt.commandName)

			// Verify metrics
			if metrics == nil {
				t.Error("Expected metrics to be collected, but got nil")
				return
			}

			// Compare flags
			if len(metrics.Flags) != len(tt.expected.Flags) {
				t.Errorf("Expected %d flags, got %d", len(tt.expected.Flags), len(metrics.Flags))
			}
			for i, flag := range tt.expected.Flags {
				if i >= len(metrics.Flags) || metrics.Flags[i] != flag {
					t.Errorf("Expected flag %s at index %d, got %s", flag, i, metrics.Flags[i])
				}
			}

			// Compare system information
			if metrics.Platform != tt.expected.Platform {
				t.Errorf("Expected Platform %s, got %s", tt.expected.Platform, metrics.Platform)
			}
			if metrics.Architecture != tt.expected.Architecture {
				t.Errorf("Expected Architecture %s, got %s", tt.expected.Architecture, metrics.Architecture)
			}
			if metrics.IsCI != tt.expected.IsCI {
				t.Errorf("Expected IsCI %v, got %v", tt.expected.IsCI, metrics.IsCI)
			}
			if metrics.CISystem != tt.expected.CISystem {
				t.Errorf("Expected CISystem %s, got %s", tt.expected.CISystem, metrics.CISystem)
			}
			if metrics.IsContainer != tt.expected.IsContainer {
				t.Errorf("Expected IsContainer %v, got %v", tt.expected.IsContainer, metrics.IsContainer)
			}
		})
	}
}

func TestGetCollectedMetricsDoesNotClearData(t *testing.T) {
	// Clear any existing metrics
	ClearAllMetrics()

	commandName := "test-clear-command"
	flags := []string{"test-flag"}

	// Collect metrics
	CollectMetrics(commandName, flags)

	// Retrieve metrics first time
	metrics := GetCollectedMetrics(commandName)
	if metrics == nil {
		t.Error("Expected metrics to be collected")
		return
	}

	// Retrieve metrics second time should still return data (not cleared automatically)
	metrics2 := GetCollectedMetrics(commandName)
	if metrics2 == nil {
		t.Error("Expected metrics to still be available after retrieval")
		return
	}

	// Verify data is the same
	if len(metrics.Flags) != len(metrics2.Flags) {
		t.Error("Expected same metrics data on repeated retrieval")
	}

	// Manually clear and verify
	ClearAllMetrics()
	metrics3 := GetCollectedMetrics(commandName)
	if metrics3 != nil {
		t.Error("Expected metrics to be cleared after explicit clear")
	}
}

func TestDetectCISystem(t *testing.T) {
	// Save original environment
	originalEnv := make(map[string]string)
	ciEnvVars := []string{
		"JENKINS_URL", "TRAVIS", "CIRCLECI", "GITHUB_ACTIONS",
		"GITLAB_CI", "BUILDKITE", "BAMBOO_BUILD_KEY", "TF_BUILD",
		"TEAMCITY_VERSION", "DRONE", "BITBUCKET_BUILD_NUMBER",
		"CODEBUILD_BUILD_ID", "CI",
	}

	for _, envVar := range ciEnvVars {
		originalEnv[envVar] = os.Getenv(envVar)
		_ = os.Unsetenv(envVar)
	}

	// Restore environment after test
	defer func() {
		for envVar, value := range originalEnv {
			if value != "" {
				if err := os.Setenv(envVar, value); err != nil {
					t.Logf("failed restoring %s: %v", envVar, err)
				}
			} else {
				_ = os.Unsetenv(envVar)
			}
		}
	}()

	tests := []struct {
		name     string
		envVar   string
		envValue string
		expected string
	}{
		{"GitHub Actions", "GITHUB_ACTIONS", "true", "github_actions"},
		{"Jenkins", "JENKINS_URL", "http://jenkins.example.com", "jenkins"},
		{"GitLab CI", "GITLAB_CI", "true", "gitlab"},
		{"CircleCI", "CIRCLECI", "true", "circleci"},
		{"Travis", "TRAVIS", "true", "travis"},
		{"Azure DevOps", "TF_BUILD", "True", "azure_devops"},
		{"Generic CI", "CI", "true", "unknown"},
		{"No CI", "", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear all CI environment variables
			for _, envVar := range ciEnvVars {
				_ = os.Unsetenv(envVar)
			}

			// Set the specific test environment variable
			if tt.envVar != "" {
				if err := os.Setenv(tt.envVar, tt.envValue); err != nil {
					t.Fatalf("failed setting env %s: %v", tt.envVar, err)
				}
			}

			result := detectCISystem()
			if result != tt.expected {
				t.Errorf("Expected CI system %s, got %s", tt.expected, result)
			}
		})
	}
}

func TestIsRunningInContainer(t *testing.T) {
	// This test will mostly work on the actual environment
	// We can't easily mock filesystem calls without more complex mocking
	result := isRunningInContainer()

	// Just verify it returns a boolean value
	if result != true && result != false {
		t.Error("isRunningInContainer should return a boolean value")
	}

	// Test with environment variable
	originalContainer := os.Getenv("container")
	defer func() {
		if originalContainer != "" {
			_ = os.Setenv("container", originalContainer)
		} else {
			_ = os.Unsetenv("container")
		}
	}()

	if err := os.Setenv("container", "docker"); err != nil {
		t.Fatalf("failed setting env container: %v", err)
	}
	if !isRunningInContainer() {
		t.Error("Expected container detection when 'container' env var is set")
	}

	_ = os.Unsetenv("container")

	// Test with Kubernetes environment
	originalK8s := os.Getenv("KUBERNETES_SERVICE_HOST")
	defer func() {
		if originalK8s != "" {
			_ = os.Setenv("KUBERNETES_SERVICE_HOST", originalK8s)
		} else {
			_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
		}
	}()

	if err := os.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1"); err != nil {
		t.Fatalf("failed setting env KUBERNETES_SERVICE_HOST: %v", err)
	}
	if !isRunningInContainer() {
		t.Error("Expected container detection when Kubernetes env var is set")
	}
}

func TestMetricsDataStructure(t *testing.T) {
	metrics := &MetricsData{
		Flags:        []string{"test-flag1", "test-flag2"},
		Platform:     "test-os",
		Architecture: "test-arch",
		IsCI:         true,
		CISystem:     "test-ci",
		IsContainer:  false,
	}

	// Verify all fields are properly set
	if len(metrics.Flags) != 2 {
		t.Errorf("Expected 2 flags, got %d", len(metrics.Flags))
	}
	if metrics.Flags[0] != "test-flag1" {
		t.Errorf("Expected first flag to be 'test-flag1', got %s", metrics.Flags[0])
	}
	if metrics.Platform != "test-os" {
		t.Errorf("Expected Platform to be 'test-os', got %s", metrics.Platform)
	}
	if metrics.Architecture != "test-arch" {
		t.Errorf("Expected Architecture to be 'test-arch', got %s", metrics.Architecture)
	}
	if !metrics.IsCI {
		t.Error("Expected IsCI to be true")
	}
	if metrics.CISystem != "test-ci" {
		t.Errorf("Expected CISystem to be 'test-ci', got %s", metrics.CISystem)
	}
	if metrics.IsContainer {
		t.Error("Expected IsContainer to be false")
	}
}

// TestCommand implements the Command interface for E2E testing
type TestCommand struct {
	name           string
	flags          []string
	serverDetails  *config.ServerDetails
	executionError error
	executed       bool
}

func (tc *TestCommand) Run() error {
	tc.executed = true
	return tc.executionError
}

func (tc *TestCommand) ServerDetails() (*config.ServerDetails, error) {
	if tc.serverDetails != nil {
		return tc.serverDetails, nil
	}
	return &config.ServerDetails{
		ArtifactoryUrl: "https://test-e2e.jfrog.io/artifactory/",
		User:           "test-user",
		Password:       "test-password",
	}, nil
}

func (tc *TestCommand) CommandName() string {
	return tc.name
}

func (tc *TestCommand) GetFlags() []string {
	return tc.flags
}

func TestE2EBasicMetricsFlow(t *testing.T) {
	// Clear metrics to start fresh
	ClearAllMetrics()
	commandName := "upload"
	flags := []string{"recursive", "threads", "dry-run"}
	CollectMetrics(commandName, flags)
	cmd := &TestCommand{
		name:  commandName,
		flags: flags,
	}
	err := Exec(cmd)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if !cmd.executed {
		t.Error("Command should have been executed")
	}
	CollectMetrics(commandName, flags)
	metrics := GetCollectedMetrics(commandName)

	if metrics == nil {
		t.Error("Metrics should be collected")
		return
	}
	if len(metrics.Flags) != len(flags) {
		t.Errorf("Expected %d flags, got %d", len(flags), len(metrics.Flags))
	}
	if metrics.Platform != runtime.GOOS {
		t.Errorf("Expected Platform %s, got %s", runtime.GOOS, metrics.Platform)
	}
	if metrics.Architecture != runtime.GOARCH {
		t.Errorf("Expected Architecture %s, got %s", runtime.GOARCH, metrics.Architecture)
	}
}

func TestE2EGitHubActionsEnvironment(t *testing.T) {
	// Setup GitHub Actions environment
	originalGH := os.Getenv("GITHUB_ACTIONS")
	originalCI := os.Getenv("CI")

	if err := os.Setenv("GITHUB_ACTIONS", "true"); err != nil {
		t.Fatalf("failed setting GITHUB_ACTIONS: %v", err)
	}
	if err := os.Setenv("CI", "true"); err != nil {
		t.Fatalf("failed setting CI: %v", err)
	}

	defer func() {
		if originalGH == "" {
			_ = os.Unsetenv("GITHUB_ACTIONS")
		} else {
			_ = os.Setenv("GITHUB_ACTIONS", originalGH)
		}
		if originalCI == "" {
			_ = os.Unsetenv("CI")
		} else {
			_ = os.Setenv("CI", originalCI)
		}
	}()

	ClearAllMetrics()

	commandName := "download"
	flags := []string{"threads", "flat"}

	// Collect metrics
	CollectMetrics(commandName, flags)
	metrics := GetCollectedMetrics(commandName)

	if metrics == nil {
		t.Error("Metrics should be collected")
		return
	}

	if !metrics.IsCI {
		t.Error("Should detect CI environment")
	}
	if metrics.CISystem != "github_actions" {
		t.Errorf("Expected CI system 'github_actions', got '%s'", metrics.CISystem)
	}
}

func TestE2EVisibilityIntegration(t *testing.T) {
	ClearAllMetrics()

	commandName := "full-integration-test"
	flags := []string{"recursive", "threads", "exclude", "dry-run"}

	// Collect metrics
	CollectMetrics(commandName, flags)
	metrics := GetCollectedMetrics(commandName)

	if metrics == nil {
		t.Error("Metrics should be collected")
		return
	}

	// Create visibility metrics
	visibilityData := &visibility.MetricsData{
		Flags:        metrics.Flags,
		Platform:     metrics.Platform,
		Architecture: metrics.Architecture,
		IsCI:         metrics.IsCI,
		CISystem:     metrics.CISystem,
		IsContainer:  metrics.IsContainer,
	}

	visibilityMetric := visibility.NewCommandsCountMetricWithEnhancedData(commandName, visibilityData)

	// Verify metric structure
	if visibilityMetric.Name != "jfcli_commands_count" {
		t.Errorf("Expected metric name 'jfcli_commands_count', got %s", visibilityMetric.Name)
	}
	if visibilityMetric.Value != 1 {
		t.Errorf("Expected metric value 1, got %d", visibilityMetric.Value)
	}

	// Verify JSON serialization
	metricJSON, err := json.Marshal(visibilityMetric)
	if err != nil {
		t.Errorf("Failed to marshal metric: %v", err)
	}

	jsonStr := string(metricJSON)
	if !strings.Contains(jsonStr, "flags") {
		t.Error("JSON should contain flags")
	}
	if !strings.Contains(jsonStr, "platform") {
		t.Error("JSON should contain platform")
	}
	if !strings.Contains(jsonStr, "architecture") {
		t.Error("JSON should contain architecture")
	}
}

func TestE2EFlagSanitization(t *testing.T) {
	ClearAllMetrics()

	testCases := []struct {
		name     string
		flags    []string
		expected []string
	}{
		{
			name:     "Safe flags only",
			flags:    []string{"recursive", "threads", "dry-run"},
			expected: []string{"recursive", "threads", "dry-run"},
		},
		{
			name:     "Empty flags",
			flags:    []string{},
			expected: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			commandName := "sanitization-test-" + strings.ReplaceAll(tc.name, " ", "-")

			// Collect metrics
			CollectMetrics(commandName, tc.flags)
			metrics := GetCollectedMetrics(commandName)

			if metrics == nil {
				t.Error("Metrics should be collected")
				return
			}

			sanitized := metrics.Flags
			if len(sanitized) != len(tc.expected) {
				t.Errorf("Expected %d sanitized flags, got %d", len(tc.expected), len(sanitized))
			}
			for i, expected := range tc.expected {
				if i >= len(sanitized) || sanitized[i] != expected {
					t.Errorf("Expected flag %s at index %d, got %s", expected, i, sanitized[i])
				}
			}
		})
	}
}

func TestE2EConcurrentMetricsCollection(t *testing.T) {
	ClearAllMetrics()

	numCommands := 5
	done := make(chan struct{}, numCommands)

	// Simulate concurrent command executions
	for i := 0; i < numCommands; i++ {
		go func(id int) {
			defer func() { done <- struct{}{} }()

			commandName := fmt.Sprintf("concurrent-cmd-%d", id)
			flags := []string{fmt.Sprintf("flag-%d", id)}

			// Collect metrics
			CollectMetrics(commandName, flags)

			// Verify metrics were collected
			metrics := GetCollectedMetrics(commandName)
			if metrics == nil {
				t.Errorf("Metrics should be collected for command %s", commandName)
				return
			}

			if len(metrics.Flags) != 1 || metrics.Flags[0] != flags[0] {
				t.Errorf("Expected flag %s, got %v", flags[0], metrics.Flags)
			}
		}(i)
	}

	// Wait for all goroutines to complete
	for i := 0; i < numCommands; i++ {
		select {
		case <-done:
			// Success
		case <-time.After(time.Second * 2):
			t.Fatal("Timeout waiting for concurrent operations")
		}
	}
}

func TestE2EMetricsClearing(t *testing.T) {
	ClearAllMetrics()

	commandName := "clear-test-command"
	flags := []string{"test-flag"}

	// Collect metrics
	CollectMetrics(commandName, flags)

	// Retrieve metrics (should NOT clear them - that's done by Exec)
	metrics1 := GetCollectedMetrics(commandName)
	if metrics1 == nil {
		t.Error("First retrieval should return metrics")
	}

	// Clear metrics explicitly
	ClearAllMetrics()

	// Try to retrieve again (should be nil after clearing)
	metrics2 := GetCollectedMetrics(commandName)
	if metrics2 != nil {
		t.Error("After clearing, retrieval should return nil")
	}
}

func TestE2EEnvironmentDetection(t *testing.T) {
	ClearAllMetrics()

	// Test Jenkins detection - isolate from existing CI env (e.g., GitHub Actions)
	ciEnvVars := []string{
		"JENKINS_URL", "TRAVIS", "CIRCLECI", "GITHUB_ACTIONS",
		"GITLAB_CI", "BUILDKITE", "BAMBOO_BUILD_KEY", "TF_BUILD",
		"TEAMCITY_VERSION", "DRONE", "BITBUCKET_BUILD_NUMBER",
		"CODEBUILD_BUILD_ID", "CI",
	}
	originalEnv := make(map[string]string, len(ciEnvVars))
	for _, envVar := range ciEnvVars {
		originalEnv[envVar] = os.Getenv(envVar)
		_ = os.Unsetenv(envVar)
	}
	defer func() {
		for k, v := range originalEnv {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	// Set Jenkins env var explicitly
	if err := os.Setenv("JENKINS_URL", "http://jenkins.test"); err != nil {
		t.Fatalf("failed setting JENKINS_URL: %v", err)
	}

	commandName := "jenkins-test"
	flags := []string{"test-flag"}

	CollectMetrics(commandName, flags)
	metrics := GetCollectedMetrics(commandName)

	if metrics == nil {
		t.Error("Metrics should be collected")
		return
	}

	if !metrics.IsCI {
		t.Error("Should detect CI environment")
	}
	if metrics.CISystem != "jenkins" {
		t.Errorf("Expected CI system 'jenkins', got '%s'", metrics.CISystem)
	}
}

// MockCommand implements the Command interface for testing
type MockCommand struct {
	name               string
	serverDetails      *config.ServerDetails
	serverDetailsError error
	runFunc            func() error
	shouldError        bool
}

func (m *MockCommand) Run() error {
	if m.runFunc != nil {
		return m.runFunc()
	}
	if m.shouldError {
		return mockError("mock command error")
	}
	return nil
}

func (m *MockCommand) ServerDetails() (*config.ServerDetails, error) {
	if m.serverDetailsError != nil {
		return nil, m.serverDetailsError
	}
	if m.serverDetails != nil {
		return m.serverDetails, nil
	}
	return &config.ServerDetails{
		ArtifactoryUrl: "https://test.jfrog.io/artifactory/",
		User:           "test-user",
		Password:       "test-password",
	}, nil
}

func (m *MockCommand) CommandName() string {
	return m.name
}

type mockError string

func (e mockError) Error() string {
	return string(e)
}

func TestExecWithBasicCommand(t *testing.T) {
	// Clear any existing metrics
	globalMetricsCollector.mu.Lock()
	globalMetricsCollector.metricsData = make(map[string]*MetricsData)
	globalMetricsCollector.mu.Unlock()

	commandName := "test-basic-command"
	executed := false

	cmd := &MockCommand{
		name: commandName,
		runFunc: func() error {
			executed = true
			return nil
		},
	}

	err := Exec(cmd)

	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	if !executed {
		t.Error("Expected command to be executed")
	}
}

func TestExecUnblocksWhenServerDetailsFails(t *testing.T) {
	commandName := "test-server-details-error"
	done := make(chan struct{})
	cmd := &MockCommand{
		name:               commandName,
		serverDetailsError: errors.New("server details unavailable"),
	}
	go func() {
		_ = Exec(cmd)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Exec blocked: usage goroutine did not signal after ServerDetails error (regression JGC-485)")
	}
}

func TestExecWithCommandError(t *testing.T) {
	commandName := "test-error-command"

	cmd := &MockCommand{
		name:        commandName,
		shouldError: true,
	}

	err := Exec(cmd)

	if err == nil {
		t.Error("Expected command to return error")
	}

	if err.Error() != "mock command error" {
		t.Errorf("Expected specific error message, got %v", err)
	}
}

func TestReportUsageToVisibilitySystemWithMetrics(t *testing.T) {
	// Clear any existing metrics
	globalMetricsCollector.mu.Lock()
	globalMetricsCollector.metricsData = make(map[string]*MetricsData)
	globalMetricsCollector.mu.Unlock()

	commandName := "test-metrics-command"
	flags := []string{"verbose", "recursive"}

	// Collect metrics first
	CollectMetrics(commandName, flags)

	// Step 2: Create command for testing server details
	cmd := &MockCommand{
		name: commandName,
		serverDetails: &config.ServerDetails{
			ArtifactoryUrl: "https://test.jfrog.io/artifactory/",
		},
	}

	// This will test the reportUsageToVisibilitySystem function indirectly
	// In a real scenario, this would send metrics to the visibility system
	serverDetails, err := cmd.ServerDetails()
	if err != nil {
		t.Errorf("Unexpected error getting server details: %v", err)
		return
	}

	// Verify that metrics exist before reporting
	metrics := GetCollectedMetrics(commandName)
	if metrics == nil {
		t.Error("Expected metrics to be collected")
		return
	}

	// Verify the metrics content
	if len(metrics.Flags) != 2 {
		t.Errorf("Expected 2 flags, got %d", len(metrics.Flags))
	}

	// Test the visibility metric creation
	visibilityMetricsData := &visibility.MetricsData{
		Flags:        metrics.Flags,
		Platform:     metrics.Platform,
		Architecture: metrics.Architecture,
		IsCI:         metrics.IsCI,
		CISystem:     metrics.CISystem,
		IsContainer:  metrics.IsContainer,
	}

	metric := visibility.NewCommandsCountMetricWithEnhancedData(commandName, visibilityMetricsData)

	if metric.Value != 1 {
		t.Errorf("Expected metric value to be 1, got %d", metric.Value)
	}

	if metric.Name != "jfcli_commands_count" {
		t.Errorf("Expected metric name to be 'jfcli_commands_count', got %s", metric.Name)
	}

	// Verify that serverDetails is properly formed
	if serverDetails.ArtifactoryUrl == "" {
		t.Error("Expected server details to have ArtifactoryUrl")
	}
}

func TestReportUsageToVisibilitySystemWithoutMetrics(t *testing.T) {
	// Clear any existing metrics
	globalMetricsCollector.mu.Lock()
	globalMetricsCollector.metricsData = make(map[string]*MetricsData)
	globalMetricsCollector.mu.Unlock()

	commandName := "test-no-metrics-command"

	// Don't collect any metrics first

	// Verify that no metrics exist
	metrics := GetCollectedMetrics(commandName)
	if metrics != nil {
		t.Error("Expected no metrics to be collected")
		return
	}

	// Test the visibility metric creation without enhanced data
	metric := visibility.NewCommandsCountMetric(commandName)

	if metric.Value != 1 {
		t.Errorf("Expected metric value to be 1, got %d", metric.Value)
	}

	if metric.Name != "jfcli_commands_count" {
		t.Errorf("Expected metric name to be 'jfcli_commands_count', got %s", metric.Name)
	}
}

func TestSetPackageAliasContext(t *testing.T) {
	ClearAllMetrics()
	// Ensure context is clear before test
	globalMetricsCollector.packageAliasContext = ""

	commandName := "npm_install"
	flags := []string{"save-dev"}

	// Set the package alias context (simulates DispatchIfAlias -> runJFMode)
	SetPackageAliasContext("npm")

	// Collect metrics (simulates commands.Exec)
	CollectMetrics(commandName, flags)

	metrics := GetCollectedMetrics(commandName)
	if metrics == nil {
		t.Fatal("Expected metrics to be collected")
	}
	if !metrics.PackageAlias {
		t.Error("Expected PackageAlias to be true")
	}
	if metrics.PackageManager != "npm" {
		t.Errorf("Expected PackageManager 'npm', got '%s'", metrics.PackageManager)
	}

	// packageAliasContext must be cleared after CollectMetrics
	if globalMetricsCollector.packageAliasContext != "" {
		t.Errorf("Expected packageAliasContext to be cleared, got '%s'", globalMetricsCollector.packageAliasContext)
	}
}

func TestCollectMetrics_WithoutPackageAlias(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	commandName := "rt_upload"
	CollectMetrics(commandName, nil)

	metrics := GetCollectedMetrics(commandName)
	if metrics == nil {
		t.Fatal("Expected metrics to be collected")
	}
	if metrics.PackageAlias {
		t.Error("Expected PackageAlias to be false when not set")
	}
	if metrics.PackageManager != "" {
		t.Errorf("Expected PackageManager to be empty, got '%s'", metrics.PackageManager)
	}
}

func TestSetPackageManagerContext(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	commandName := "npm_install"
	flags := []string{"save-dev"}

	// Set the package manager context (simulates a direct `jf npm install` invocation).
	SetPackageManagerContext("npm")
	CollectMetrics(commandName, flags)

	metrics := GetCollectedMetrics(commandName)
	if metrics == nil {
		t.Fatal("Expected metrics to be collected")
	}
	if metrics.PackageAlias {
		t.Error("Expected PackageAlias to be false for direct invocation")
	}
	if metrics.PackageManager != "npm" {
		t.Errorf("Expected PackageManager 'npm', got '%s'", metrics.PackageManager)
	}

	// packageManagerContext must be cleared after CollectMetrics.
	if globalMetricsCollector.packageManagerContext != "" {
		t.Errorf("Expected packageManagerContext to be cleared, got '%s'", globalMetricsCollector.packageManagerContext)
	}
}

func TestSetPackageManagerContext_AliasWinsWhenBothSet(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	// Both contexts set: alias must take precedence to preserve existing
	// alias-dispatch semantics. PackageAlias is true and PackageManager uses
	// the alias tool name.
	SetPackageAliasContext("npm")
	SetPackageManagerContext("pip")
	CollectMetrics("npm_install", nil)

	metrics := GetCollectedMetrics("npm_install")
	if metrics == nil {
		t.Fatal("Expected metrics to be collected")
	}
	if !metrics.PackageAlias {
		t.Error("Expected PackageAlias to be true when alias context set")
	}
	if metrics.PackageManager != "npm" {
		t.Errorf("Expected PackageManager 'npm' (alias wins), got '%s'", metrics.PackageManager)
	}
	if globalMetricsCollector.packageAliasContext != "" || globalMetricsCollector.packageManagerContext != "" {
		t.Error("Expected both context fields to be cleared after CollectMetrics")
	}
}

func TestMetricsIntegrationFlow(t *testing.T) {
	// Clear any existing metrics
	globalMetricsCollector.mu.Lock()
	globalMetricsCollector.metricsData = make(map[string]*MetricsData)
	globalMetricsCollector.mu.Unlock()

	commandName := "integration-test-command"
	flags := []string{"recursive", "threads", "exclude"}

	// Step 1: Collect metrics (simulates CLI flag interception)
	CollectMetrics(commandName, flags)

	// Step 2: Create and execute command
	executed := false
	cmd := &MockCommand{
		name: commandName,
		runFunc: func() error {
			executed = true
			return nil
		},
	}

	// Step 3: Execute command (this would normally trigger metrics reporting)
	err := Exec(cmd)
	if err != nil {
		t.Errorf("Unexpected error executing command: %v", err)
	}

	if !executed {
		t.Error("Expected command to be executed")
	}

	// Step 4: Verify metrics were collected and can be retrieved
	// Note: In the real flow, GetCollectedMetrics is called during reportUsageToVisibilitySystem
	// and the metrics are cleared after retrieval

	// Since Exec() -> reportUsage() -> reportUsageToVisibilitySystem() -> GetCollectedMetrics()
	// the metrics should have been cleared. Let's test this behavior by collecting again
	// and then manually calling the visibility system integration

	CollectMetrics(commandName, flags)

	// Get metrics (this simulates what happens in reportUsageToVisibilitySystem)
	metrics := GetCollectedMetrics(commandName)
	if metrics == nil {
		t.Error("Expected metrics to be available")
		return
	}

	// Verify metrics content
	if len(metrics.Flags) != 3 {
		t.Errorf("Expected 3 flags, got %d", len(metrics.Flags))
	}

	expectedFlags := []string{"recursive", "threads", "exclude"}
	for i, expectedFlag := range expectedFlags {
		if i >= len(metrics.Flags) || metrics.Flags[i] != expectedFlag {
			t.Errorf("Expected flag %s at index %d, got %s", expectedFlag, i, metrics.Flags[i])
		}
	}

	// Verify system information is collected
	if metrics.Platform == "" {
		t.Error("Expected Platform to be populated")
	}

	if metrics.Architecture == "" {
		t.Error("Expected Architecture to be populated")
	}

	// Simulate cleanup done in reportUsageToVisibilitySystem
	ClearAllMetrics()

	// Verify metrics are cleared after cleanup
	metricsAfter := GetCollectedMetrics(commandName)
	if metricsAfter != nil {
		t.Error("Expected metrics to be cleared after retrieval")
	}
}

// TestAgentContextEndToEnd verifies that agent/is_agent/client/model/
// is_interactive signals survive the full chain: env -> ExecutionContext -> CollectMetrics ->
// GetCollectedMetrics -> visibility.MetricsData -> commandsCountLabels -> wire JSON.
// This guards against any field being dropped at the boundaries between layers.
func TestAgentContextEndToEnd(t *testing.T) {
	ClearAllMetrics()
	clearAgentEnvVars(t)
	t.Setenv("CURSOR_AGENT", "1")
	t.Setenv(envCursorTraceID, "trace-123")
	t.Setenv(envTermProgram, nameVSCode)
	t.Setenv(envJFrogCLIAIModel, "opus-4.7")
	resetExecutionContextForTest(t)

	commandName := "rt_download"
	flags := []string{"recursive"}

	CollectMetrics(commandName, flags)

	collected := GetCollectedMetrics(commandName)
	if collected == nil {
		t.Fatal("Expected metrics to be collected")
	}
	if !collected.IsAgent || collected.Agent != nameCursor {
		t.Errorf("collected IsAgent/Agent wrong: IsAgent=%v Agent=%q", collected.IsAgent, collected.Agent)
	}
	if collected.Client != nameCursor || collected.Model != "opus-4.7" {
		t.Errorf("collected Client/Model wrong: Client=%q Model=%q", collected.Client, collected.Model)
	}

	visibilityData := &visibility.MetricsData{
		Flags:          collected.Flags,
		Platform:       collected.Platform,
		Architecture:   collected.Architecture,
		IsCI:           collected.IsCI,
		CISystem:       collected.CISystem,
		IsContainer:    collected.IsContainer,
		IsAgent:        collected.IsAgent,
		Agent:          collected.Agent,
		Client:         collected.Client,
		Model:          collected.Model,
		IsInteractive:  collected.IsInteractive,
		PackageAlias:   collected.PackageAlias,
		PackageManager: collected.PackageManager,
	}

	metric := visibility.NewCommandsCountMetricWithEnhancedData(commandName, visibilityData)
	metricJSON, err := json.Marshal(metric)
	if err != nil {
		t.Fatalf("json marshal failed: %v", err)
	}

	wire := string(metricJSON)
	if !strings.Contains(wire, `"is_agent":"true"`) {
		t.Errorf("wire JSON missing is_agent=true: %s", wire)
	}
	if !strings.Contains(wire, `"agent":"`+nameCursor+`"`) {
		t.Errorf("wire JSON missing agent=%s: %s", nameCursor, wire)
	}
	if !strings.Contains(wire, `"client":"`+nameCursor+`"`) {
		t.Errorf("wire JSON missing client=%s: %s", nameCursor, wire)
	}
	if !strings.Contains(wire, `"model":"opus-4.7"`) {
		t.Errorf("wire JSON missing model=opus-4.7: %s", wire)
	}
	if !strings.Contains(wire, `"is_interactive":`) {
		t.Errorf("wire JSON missing is_interactive: %s", wire)
	}
}

// TestExecWithPackageManager verifies that ExecWithPackageManager stamps the
// package_manager label in the collected metrics before the command runs.
func TestExecWithPackageManager(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	commandName := "rt_go"
	cmd := &MockCommand{name: commandName}

	if err := ExecWithPackageManager(cmd, "go"); err != nil {
		t.Fatalf("ExecWithPackageManager returned unexpected error: %v", err)
	}

	m := GetCollectedMetrics(commandName)
	if m == nil {
		t.Fatal("expected metrics to be collected after ExecWithPackageManager")
	}
	if m.PackageManager != "go" {
		t.Errorf("PackageManager: got %q want %q", m.PackageManager, "go")
	}
	if m.PackageAlias {
		t.Errorf("PackageAlias should be false for direct ExecWithPackageManager call, got true")
	}
}

// TestExecWithPackageManager_AliasWins verifies that when both alias context and
// package manager are set, alias wins (is_package_alias=true, package_manager=alias value).
func TestExecWithPackageManager_AliasWins(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	commandName := "rt_npm_install"
	cmd := &MockCommand{name: commandName}

	// Simulate alias path setting alias context first
	SetPackageAliasContext("npm")
	// Then ExecWithPackageManager also called (shouldn't override alias)
	if err := ExecWithPackageManager(cmd, "npm"); err != nil {
		t.Fatalf("ExecWithPackageManager returned unexpected error: %v", err)
	}

	m := GetCollectedMetrics(commandName)
	if m == nil {
		t.Fatal("expected metrics to be collected")
	}
	if !m.PackageAlias {
		t.Error("PackageAlias should be true when alias context was set")
	}
	if m.PackageManager != "npm" {
		t.Errorf("PackageManager: got %q want %q", m.PackageManager, "npm")
	}
}

// TestExec_NonPMCommand_NoPackageManagerFields verifies that running a plain
// non-PM command via Exec (e.g. rt_ping, rt_upload) does NOT set package_manager
// or package_alias in the collected metrics.
func TestExec_NonPMCommand_NoPackageManagerFields(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	cmd := &MockCommand{name: "rt_ping"}
	if err := Exec(cmd); err != nil {
		t.Fatalf("Exec returned unexpected error: %v", err)
	}

	m := GetCollectedMetrics("rt_ping")
	if m == nil {
		t.Fatal("expected metrics to be collected")
	}
	if m.PackageAlias {
		t.Errorf("PackageAlias should be false for non-PM command, got true")
	}
	if m.PackageManager != "" {
		t.Errorf("PackageManager should be empty for non-PM command, got %q", m.PackageManager)
	}
}

// TestExec_NonPMAfterPM_NoLeakage verifies that running a non-PM command after
// a PM command does NOT inherit the previous command's package_manager.
// This guards against context leakage between sequential command executions.
func TestExec_NonPMAfterPM_NoLeakage(t *testing.T) {
	ClearAllMetrics()
	globalMetricsCollector.packageAliasContext = ""
	globalMetricsCollector.packageManagerContext = ""

	// First: run a PM command
	pmCmd := &MockCommand{name: "rt_go"}
	if err := ExecWithPackageManager(pmCmd, "go"); err != nil {
		t.Fatalf("ExecWithPackageManager: %v", err)
	}
	pmMetrics := GetCollectedMetrics("rt_go")
	if pmMetrics == nil || pmMetrics.PackageManager != "go" {
		t.Fatalf("PM command should have PackageManager=go, got: %+v", pmMetrics)
	}

	// Second: run a non-PM command immediately after
	nonPMCmd := &MockCommand{name: "rt_ping"}
	if err := Exec(nonPMCmd); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	nonPMMetrics := GetCollectedMetrics("rt_ping")
	if nonPMMetrics == nil {
		t.Fatal("expected metrics to be collected for non-PM command")
	}
	if nonPMMetrics.PackageManager != "" {
		t.Errorf("non-PM command leaked package_manager=%q from previous PM command", nonPMMetrics.PackageManager)
	}
	if nonPMMetrics.PackageAlias {
		t.Errorf("non-PM command leaked package_alias=true from previous PM command")
	}
}

func TestVisibilityMetricReportsAuthTypeOnly(t *testing.T) {
	// A dummy value that must never appear in the metric.
	const sensitiveValue = "dummy-value-for-auth-type-test"
	testCases := []struct {
		name          string
		serverDetails *config.ServerDetails
		expected      string
	}{
		{name: "password", serverDetails: &config.ServerDetails{User: "admin", Password: sensitiveValue}, expected: "password"},
		{name: "access token", serverDetails: &config.ServerDetails{AccessToken: sensitiveValue + ".payload.signature"}, expected: "access_token"},
		{name: "no credentials", serverDetails: &config.ServerDetails{}, expected: "none"},
	}
	for _, testCase := range testCases {
		// The auth type is reported whether or not the command collected metrics.
		for _, collected := range []bool{true, false} {
			t.Run(testCase.name+", metrics collected: "+strconv.FormatBool(collected), func(t *testing.T) {
				ClearAllMetrics()
				defer ClearAllMetrics()
				commandName := "auth-type-command"
				if collected {
					CollectMetrics(commandName, nil)
				}

				metricJSON, err := json.Marshal(newVisibilityCommandsCountMetric(commandName, testCase.serverDetails))
				if err != nil {
					t.Fatalf("Failed to marshal metric: %v", err)
				}
				if !strings.Contains(string(metricJSON), `"auth_type":"`+testCase.expected+`"`) {
					t.Errorf("Expected auth_type %q in %s", testCase.expected, metricJSON)
				}
				if strings.Contains(string(metricJSON), sensitiveValue) {
					t.Errorf("The metric must not hold the credential: %s", metricJSON)
				}
			})
		}
	}
}
