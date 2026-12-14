package precheckrunner

import (
	"time"

	"github.com/jfrog/jfrog-client-go/artifactory"
	clientConfig "github.com/jfrog/jfrog-client-go/config"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
)

// A service manager that limits the time of every request, derived from the service manager it was created from.
//
// This is a private copy of the bounded manager of the native config import (transferconfig/importer_native.go). That package imports
// this one, so it cannot be shared from there without moving it, which is left out of the remote check change.
// The difference from that copy: the HTTP client retries can be turned off (see newBoundedManager).
type boundedManager struct {
	source  artifactory.ArtifactoryServicesManager
	timeout time.Duration
	manager artifactory.ArtifactoryServicesManager
}

// Creates a service manager that is identical to the source one (target server, credentials, certificates, HTTP retries),
// except that each of its requests is limited to the given time. The service manager of the command has no such limit, since
// it serves requests of any length. A request that exceeds the limit fails like a transport error.
// The client API takes the time limit when the client is created, and not per request: hence the second client.
//
// The HTTP client retries every failed request (3 times by default, with no wait), and applies the time limit to each attempt. So
// the time of a request is up to (retries + 1) x limit. Requests that the caller retries itself are created with noClientRetries,
// and their time is then the limit.
func newBoundedManager(source artifactory.ArtifactoryServicesManager, timeout time.Duration, noClientRetries bool) (*boundedManager, error) {
	sourceConfig := source.GetConfig()
	if sourceConfig == nil {
		return nil, errorutils.CheckErrorf("expected full config, but no configuration exists")
	}
	httpRetries := sourceConfig.GetHttpRetries()
	if noClientRetries {
		httpRetries = 0
	}
	boundedConfig, err := clientConfig.NewConfigBuilder().
		SetServiceDetails(sourceConfig.GetServiceDetails()).
		SetCertificatesPath(sourceConfig.GetCertificatesPath()).
		SetInsecureTls(sourceConfig.IsInsecureTls()).
		SetDryRun(sourceConfig.IsDryRun()).
		SetThreads(sourceConfig.GetThreads()).
		SetContext(sourceConfig.GetContext()).
		SetDialTimeout(sourceConfig.GetDialTimeout()).
		SetHttpRetries(httpRetries).
		SetHttpRetryWaitMilliSecs(sourceConfig.GetHttpRetryWaitMilliSecs()).
		SetOverallRequestTimeout(timeout).
		Build()
	if err != nil {
		return nil, err
	}
	manager, err := artifactory.New(boundedConfig)
	if err != nil {
		return nil, err
	}
	return &boundedManager{source: source, timeout: timeout, manager: manager}, nil
}

// Returns the service manager for requests limited to the given time, created once per source manager and limit. With no limit (zero),
// the source manager itself is returned, as for the plugin check.
func (rrc *RemoteRepositoryCheck) managerWithLimit(timeout time.Duration, noClientRetries bool, cached **boundedManager) (artifactory.ArtifactoryServicesManager, error) {
	source := *rrc.targetServicesManager
	if timeout <= 0 {
		return source, nil
	}
	if *cached == nil || (*cached).source != source || (*cached).timeout != timeout {
		bounded, err := newBoundedManager(source, timeout, noClientRetries)
		if err != nil {
			return nil, err
		}
		*cached = bounded
	}
	return (*cached).manager, nil
}

func (rrc *RemoteRepositoryCheck) startManager() (artifactory.ArtifactoryServicesManager, error) {
	// The start is retried by the command (transport errors and 5xx), so the HTTP client must not retry it as well: the time of
	// an attempt is then its limit, and the whole start is bounded by remoteUrlCheckRetries + 1 attempts.
	return rrc.managerWithLimit(rrc.startRequestTimeout, true, &rrc.startBounded)
}

func (rrc *RemoteRepositoryCheck) pollManager() (artifactory.ArtifactoryServicesManager, error) {
	// The polling is retried by the polling loop, which also stops at a wall-clock deadline. A poll that runs when the deadline
	// passes can take (HTTP client retries + 1) x its limit more, so no HTTP client retries are made for the status requests either.
	return rrc.managerWithLimit(rrc.pollRequestTimeout, true, &rrc.pollBounded)
}
