package transferconfigmerge

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	commonTests "github.com/jfrog/jfrog-cli-core/v2/common/tests"
	coreTests "github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/access/services"
	artifactoryServices "github.com/jfrog/jfrog-client-go/artifactory/services"
	clientutils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
)

const (
	quotaNumber = 1073741825
)

func TestCreateAndValidateConflicts(t *testing.T) {
	tests := []struct {
		sameKey           bool
		sameName          bool
		sameDescription   bool
		sameAdmin         bool
		sameQuotaBytes    bool
		sameSoftLimit     bool
		expectedDiffCount int
	}{
		{true, true, true, true, true, true, 0},
		{true, true, true, true, true, false, 1},
		{true, true, true, true, false, false, 2},
		{true, true, true, false, false, false, 3},
		{true, true, false, false, false, false, 4},
		{true, false, false, false, false, false, 5},
		{false, false, false, false, false, false, 6},
	}
	for _, test := range tests {
		source, target := createProjects(test.sameKey, test.sameName, test.sameDescription, test.sameAdmin, test.sameQuotaBytes, test.sameSoftLimit)
		conflicts, err := compareProjects(source, target)
		assert.NoError(t, err)
		diffCount := 0
		if conflicts != nil {
			diffCount = len(strings.Split(conflicts.DifferentProperties, ";"))
		}
		assert.Equal(t, test.expectedDiffCount, diffCount)
	}
}

func createProjects(sameKey, sameName, sameDescription, sameAdmin, sameQuotaBytes, sameSoftLimit bool) (source, target services.Project) {
	sourceKey := "ProjectKey"
	targetKey := sourceKey
	sourceName := "ProjectName"
	targetName := sourceName
	sourceDescription := "ProjectDescription"
	targetDescription := sourceDescription
	sourceAdmin := &services.AdminPrivileges{}
	targetAdmin := &services.AdminPrivileges{}
	sourceQuotaBytes := float64(quotaNumber)
	targetQuotaBytes := float64(quotaNumber)
	if !sameKey {
		targetKey = sourceKey + "Target"
	}
	if !sameName {
		targetName = sourceName + "Target"
	}
	if !sameDescription {
		targetDescription = sourceDescription + "Target"
	}
	if !sameAdmin {
		targetAdmin.ManageMembers = clientutils.Pointer(true)
		targetAdmin.IndexResources = clientutils.Pointer(true)
	}
	var sourceSoftLimit = clientutils.Pointer(false)
	var targetSoftLimit = clientutils.Pointer(false)

	if !sameSoftLimit {
		targetSoftLimit = clientutils.Pointer(true)
	}
	if !sameQuotaBytes {
		targetQuotaBytes += 125
	}
	source = services.Project{DisplayName: sourceName, Description: sourceDescription, AdminPrivileges: sourceAdmin, SoftLimit: sourceSoftLimit, StorageQuotaBytes: sourceQuotaBytes, ProjectKey: sourceKey}
	target = services.Project{DisplayName: targetName, Description: targetDescription, AdminPrivileges: targetAdmin, SoftLimit: targetSoftLimit, StorageQuotaBytes: targetQuotaBytes, ProjectKey: targetKey}
	return
}

func TestCompareInterfaces(t *testing.T) {
	first := artifactoryServices.DockerRemoteRepositoryParams{}
	first.RemoteRepositoryBaseParams = artifactoryServices.RemoteRepositoryBaseParams{Password: "ppppp"}
	first.Key = "string1"
	first.BlackedOut = clientutils.Pointer(true)
	first.AssumedOfflinePeriodSecs = clientutils.Pointer(1111)
	first.Environments = []string{"111", "aaa"}
	first.ContentSynchronisation = &artifactoryServices.ContentSynchronisation{Enabled: clientutils.Pointer(true)}

	second := artifactoryServices.DockerRemoteRepositoryParams{}
	second.RemoteRepositoryBaseParams = artifactoryServices.RemoteRepositoryBaseParams{Password: "sssss"}
	second.Key = "string2"
	second.BlackedOut = clientutils.Pointer(false)
	second.AssumedOfflinePeriodSecs = clientutils.Pointer(2222)
	second.Environments = []string{"222", "bbb"}
	second.ContentSynchronisation = &artifactoryServices.ContentSynchronisation{Enabled: clientutils.Pointer(false)}

	diff, err := compareInterfaces(first, second, filteredRepoKeys...)
	assert.NoError(t, err)
	// Expect 5 differences (password should be filtered)
	assert.Len(t, strings.Split(diff, ";"), 5)
}

// The response of Artifactory when it refuses to create a remote repository whose URL it blocks
const blockedRemoteUrlResponse = "{\n  \"errors\" : [ {\n    \"status\" : 400,\n    \"message\" : \"Found a remote repository(ies) containing blacklisted URLs\"\n  } ]\n}"

// m5: the merge command shares the transfer of the repositories with transfer-config. A remote repository that the target refuses for
// its URL is skipped, the other repositories are created, and the command fails. The error is a single line, which the table output
// shows in one cell. The details are in the log.
func TestTransferConfigMergeSkipsRemoteWithBlockedUrl(t *testing.T) {
	sourceRepos := []artifactoryServices.RepositoryDetails{{Key: "blocked-remote", Type: "remote"}, {Key: "ok-remote", Type: "remote"}, {Key: "a-local", Type: "local"}}
	var mu sync.Mutex
	var created []string
	sourceServer, sourceDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.RequestURI == "/api/system/version":
			// Below the projects version: no projects to merge, and no Access calls
			respondMerge(t, w, http.StatusOK, `{"version":"6.23.21"}`)
		case r.RequestURI == "/api/repositories":
			body, err := json.Marshal(sourceRepos)
			assert.NoError(t, err)
			respondMerge(t, w, http.StatusOK, string(body))
		case r.RequestURI == "/api/system/decrypt", r.RequestURI == "/api/system/encrypt":
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.RequestURI, "/api/repositories/"):
			repoKey := strings.TrimPrefix(r.RequestURI, "/api/repositories/")
			rclass := "remote"
			if repoKey == "a-local" {
				rclass = "local"
			}
			respondMerge(t, w, http.StatusOK, `{"key":"`+repoKey+`","rclass":"`+rclass+`","packageType":"generic","url":"https://example.invalid/"}`)
		default:
			assert.Fail(t, "Unexpected source request: "+r.Method+" "+r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer sourceServer.Close()
	targetServer, targetDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.RequestURI == "/api/repositories":
			respondMerge(t, w, http.StatusOK, "[]")
		case r.Method == http.MethodPut && r.RequestURI == "/api/repositories/blocked-remote":
			respondMerge(t, w, http.StatusBadRequest, blockedRemoteUrlResponse)
		case r.Method == http.MethodPut && strings.HasPrefix(r.RequestURI, "/api/repositories/"):
			mu.Lock()
			created = append(created, strings.TrimPrefix(r.RequestURI, "/api/repositories/"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			assert.Fail(t, "Unexpected target request: "+r.Method+" "+r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer targetServer.Close()
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	csvPath, err := NewTransferConfigMergeCommand(sourceDetails, targetDetails).Run()

	assert.Empty(t, csvPath)
	assert.Equal(t, []string{"ok-remote", "a-local"}, created, "the transfer continues after the skipped repository")
	output := stdout.String() + stderr.String()
	assert.NotContains(t, output, "Config transfer merge completed successfully!")
	if assert.Error(t, err, "the command must fail") {
		assert.Contains(t, err.Error(), "blocked-remote")
		assert.NotContains(t, err.Error(), "\n", "the error is a single line")
	}
	assert.Contains(t, output, "--exclude-repos", "the details are in the log")
	assert.Contains(t, output, "blocks internal or private URLs", "the details are in the log")
}

func respondMerge(t *testing.T, w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, err := w.Write([]byte(body)) // #nosec G705 -- test mock server writing a fixed fixture
	assert.NoError(t, err)
}
