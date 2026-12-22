package transferfiles

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	artifactoryutils "github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-client-go/artifactory"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

// The timeout and retries of the source AQL requests, as configured in the transfer settings.
// Nil means nothing is configured, so the defaults apply.
type aqlLimits struct {
	timeout time.Duration
	retries int
}

var configuredAqlLimits atomic.Pointer[aqlLimits]

// Returns the timeout and the number of retries to use for a source AQL request.
func getAqlLimits() (timeout time.Duration, aqlRetries int) {
	if limits := configuredAqlLimits.Load(); limits != nil {
		return limits.timeout, limits.retries
	}
	return artifactoryutils.DefaultAqlTimeoutMinutes * time.Minute, artifactoryutils.DefaultAqlRetries
}

func setAqlLimits(timeout time.Duration, aqlRetries int) {
	configuredAqlLimits.Store(&aqlLimits{timeout: timeout, retries: aqlRetries})
}

// Names of the invalid settings already warned about, so a bad value in the settings file is reported once and not on every poll.
var warnedInvalidAqlSettings sync.Map

// Applies the AQL limits of the transfer settings. Nil settings, an unset value or an invalid value give the default.
func refreshAqlLimits(settings *artifactoryutils.TransferSettings) {
	timeout, aqlRetries, invalid := settings.AqlLimits()
	for _, name := range invalid {
		if _, warned := warnedInvalidAqlSettings.LoadOrStore(name, true); !warned {
			log.Warn(fmt.Sprintf("The '%s' value in the transfer settings is outside its allowed range and is ignored. The default is used.", name))
		}
	}
	setAqlLimits(timeout, aqlRetries)
}

// The message logged when a phase starts, so the limits a run used are visible in its log.
func aqlLimitsMessage() string {
	timeout, aqlRetries := getAqlLimits()
	return fmt.Sprintf("AQL requests to the source Artifactory use a timeout of %s and a maximum of %d retries.", timeout, aqlRetries)
}

// Creates the services manager that runs the AQL requests to the source Artifactory, with the configured limits.
func createAqlServiceManager(ctx context.Context, serverDetails *config.ServerDetails) (artifactory.ArtifactoryServicesManager, error) {
	timeout, aqlRetries := getAqlLimits()
	return artifactoryutils.CreateServiceManagerWithContextAndHttpClient(ctx, serverDetails, false, 0, aqlRetries, retriesWaitMilliSecs, timeout, nil)
}
