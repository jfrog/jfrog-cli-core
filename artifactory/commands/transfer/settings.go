package transfer

import (
	"fmt"
	"strconv"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/ioutils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

const MaxThreadsLimit = 1024

// The wait between the attempts of a failing AQL request, as set in the transfer command.
const aqlRetryWait = 5 * time.Second

type TransferSettingsCommand struct {
}

func NewTransferSettingsCommand() *TransferSettingsCommand {
	return &TransferSettingsCommand{}
}

func (tst *TransferSettingsCommand) Run() error {
	currSettings, err := utils.LoadTransferSettings()
	if err != nil {
		return err
	}
	currThreadsNumber := strconv.Itoa(utils.DefaultThreads)
	if currSettings != nil && currSettings.ThreadsNumber > 0 {
		currThreadsNumber = strconv.Itoa(currSettings.ThreadsNumber)
	}
	currTimeout, currRetries, _ := currSettings.AqlLimits()

	// Each answer is validated right after it is given, so a wrong one is reported before the next question.
	var threadsNumberInput string
	ioutils.ScanFromConsole("Set the maximum number of working threads", &threadsNumberInput, currThreadsNumber)
	if _, err = parseThreadsNumber(threadsNumberInput); err != nil {
		return err
	}
	var timeoutInput string
	ioutils.ScanFromConsole("Set the timeout, in minutes, of a single AQL request to the source Artifactory", &timeoutInput, strconv.Itoa(int(currTimeout/time.Minute)))
	if _, err = parseAqlTimeoutMinutes(timeoutInput); err != nil {
		return err
	}
	var retriesInput string
	ioutils.ScanFromConsole("Set the maximum number of retries of a failing AQL request to the source Artifactory", &retriesInput, strconv.Itoa(currRetries))

	conf, err := buildTransferSettings(currSettings, threadsNumberInput, timeoutInput, retriesInput)
	if err != nil {
		return err
	}
	err = utils.SaveTransferSettings(conf)
	if err != nil {
		return err
	}
	log.Output("The settings were saved successfully. It might take a few moments for the new settings to take effect.")
	savedTimeout, savedRetries, _ := conf.AqlLimits()
	log.Output(aqlWorstCaseMessage(savedTimeout, savedRetries))
	log.Output(fmt.Sprintf("Note - For Build Info repositories, the number of worker threads will be limited to %d.", utils.MaxBuildInfoThreads))
	return nil
}

func (tst *TransferSettingsCommand) ServerDetails() (*config.ServerDetails, error) {
	// There's no need to report the usage of this command.
	return nil, nil
}

func (tst *TransferSettingsCommand) CommandName() string {
	return "rt_transfer_settings"
}

// Builds the settings to save from the user's answers and the settings saved so far.
// Settings that are not asked about are kept as they are. An AQL value equal to its default is saved as unset,
// so a later change of the default applies to it.
func parseThreadsNumber(input string) (int, error) {
	threadsNumber, err := strconv.Atoi(input)
	if err != nil || threadsNumber < 1 || threadsNumber > MaxThreadsLimit {
		return 0, errorutils.CheckErrorf("the number of threads must be a number between 1 and %s", strconv.Itoa(MaxThreadsLimit))
	}
	return threadsNumber, nil
}

func parseAqlTimeoutMinutes(input string) (int, error) {
	timeoutMinutes, err := strconv.Atoi(input)
	if err != nil || timeoutMinutes < utils.MinAqlTimeoutMinutes || timeoutMinutes > utils.MaxAqlTimeoutMinutes {
		return 0, errorutils.CheckErrorf("the AQL timeout must be a number of minutes between %d and %d", utils.MinAqlTimeoutMinutes, utils.MaxAqlTimeoutMinutes)
	}
	return timeoutMinutes, nil
}

func parseAqlRetries(input string) (int, error) {
	retries, err := strconv.Atoi(input)
	if err != nil || retries < utils.MinAqlRetries || retries > utils.MaxAqlRetries {
		return 0, errorutils.CheckErrorf("the number of AQL retries must be a number between %d and %d", utils.MinAqlRetries, utils.MaxAqlRetries)
	}
	return retries, nil
}

func buildTransferSettings(current *utils.TransferSettings, threadsInput, timeoutInput, retriesInput string) (*utils.TransferSettings, error) {
	threadsNumber, err := parseThreadsNumber(threadsInput)
	if err != nil {
		return nil, err
	}
	timeoutMinutes, err := parseAqlTimeoutMinutes(timeoutInput)
	if err != nil {
		return nil, err
	}
	retries, err := parseAqlRetries(retriesInput)
	if err != nil {
		return nil, err
	}

	settings := &utils.TransferSettings{}
	if current != nil {
		*settings = *current
	}
	settings.ThreadsNumber = threadsNumber
	settings.AqlTimeoutMinutes = timeoutMinutes
	if timeoutMinutes == utils.DefaultAqlTimeoutMinutes {
		settings.AqlTimeoutMinutes = 0
	}
	settings.AqlRetries = retries
	if retries == utils.DefaultAqlRetries {
		settings.AqlRetries = 0
	}
	return settings, nil
}

// Says how long a failing AQL request can take before the CLI gives up, so the operator sees what the two values add up to.
// Each of the retries is one more attempt, and the CLI waits between attempts.
func aqlWorstCaseMessage(timeout time.Duration, retries int) string {
	attempts := retries + 1
	total := time.Duration(attempts)*timeout + time.Duration(retries)*aqlRetryWait
	return fmt.Sprintf("Note - a failing AQL request is given up after about %s (up to %d attempts of up to %s each, %d seconds apart).",
		total, attempts, timeout, int(aqlRetryWait/time.Second))
}
