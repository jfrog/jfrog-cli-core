package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/lock"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
)

const (
	// DefaultThreads is the default number of threads working while transferring Artifactory's data
	DefaultThreads = 8
	// Maximum working threads allowed to execute the AQL queries and upload chunks for build-info repositories
	MaxBuildInfoThreads = 8
	// Maximum working threads allowed to execute the AQL queries
	MaxChunkBuilderThreads = 16

	// Default, minimum and maximum of the source AQL request timeout (in minutes) and of the number of retries of a failing source AQL request.
	DefaultAqlTimeoutMinutes = 1
	MinAqlTimeoutMinutes     = 1
	MaxAqlTimeoutMinutes     = 120
	DefaultAqlRetries        = 600
	MinAqlRetries            = 1
	MaxAqlRetries            = 1000

	transferSettingsFile     = "transfer.conf"
	transferSettingsLockFile = "transfer-settings"
)

type TransferSettings struct {
	ThreadsNumber int `json:"threadsNumber,omitempty"`
	// Timeout, in minutes, of a single source AQL request. Zero means the default.
	AqlTimeoutMinutes int `json:"aqlTimeoutMinutes,omitempty"`
	// Maximum number of retries of a failing source AQL request. Zero means the default.
	AqlRetries int `json:"aqlRetries,omitempty"`
}

// AqlLimits returns the effective timeout and retry count of the source AQL requests.
// An unset field, or a nil receiver, gives the default. A value outside its allowed range also gives the default,
// and its name is returned in 'invalid' so the caller can warn about it.
func (ts *TransferSettings) AqlLimits() (timeout time.Duration, retries int, invalid []string) {
	timeout = DefaultAqlTimeoutMinutes * time.Minute
	retries = DefaultAqlRetries
	if ts == nil {
		return
	}
	if ts.AqlTimeoutMinutes != 0 {
		if ts.AqlTimeoutMinutes >= MinAqlTimeoutMinutes && ts.AqlTimeoutMinutes <= MaxAqlTimeoutMinutes {
			timeout = time.Duration(ts.AqlTimeoutMinutes) * time.Minute
		} else {
			invalid = append(invalid, "aqlTimeoutMinutes")
		}
	}
	if ts.AqlRetries != 0 {
		if ts.AqlRetries >= MinAqlRetries && ts.AqlRetries <= MaxAqlRetries {
			retries = ts.AqlRetries
		} else {
			invalid = append(invalid, "aqlRetries")
		}
	}
	return
}

func (ts *TransferSettings) CalcNumberOfThreads(buildInfoRepo bool) (chunkBuilderThreads, chunkUploaderThreads int) {
	threadsNumber := ts.ThreadsNumber
	if threadsNumber < 1 {
		// A settings file that holds only the AQL values has no thread count.
		threadsNumber = DefaultThreads
	}
	chunkBuilderThreads = threadsNumber
	chunkUploaderThreads = threadsNumber
	if buildInfoRepo && MaxBuildInfoThreads < threadsNumber {
		chunkBuilderThreads = MaxBuildInfoThreads
		chunkUploaderThreads = MaxBuildInfoThreads
	}
	if MaxChunkBuilderThreads < chunkBuilderThreads {
		chunkBuilderThreads = MaxChunkBuilderThreads
	}
	return
}

func LoadTransferSettings() (settings *TransferSettings, err error) {
	filePath, err := getSettingsFilePath()
	if err != nil {
		return
	}

	locksDirPath, err := coreutils.GetJfrogLocksDir()
	if err != nil {
		return nil, err
	}
	unlockFunc, err := lock.CreateLock(filepath.Join(locksDirPath, transferSettingsLockFile))
	// Defer the lockFile.Unlock() function before throwing a possible error to avoid deadlock situations.
	defer func() {
		err = errors.Join(err, unlockFunc())
	}()
	if err != nil {
		return
	}

	exists, err := fileutils.IsFileExists(filePath, false)
	if err != nil || !exists {
		return
	}
	content, err := fileutils.ReadFile(filePath)
	if err != nil {
		return
	}
	err = errorutils.CheckError(json.Unmarshal(content, &settings))
	return
}

func SaveTransferSettings(settings *TransferSettings) (err error) {
	b, err := json.Marshal(&settings)
	if err != nil {
		err = errorutils.CheckError(err)
		return
	}
	var contentBuffer bytes.Buffer
	err = errorutils.CheckError(json.Indent(&contentBuffer, b, "", "  "))
	if err != nil {
		return
	}
	bytesContent := contentBuffer.Bytes()
	filePath, err := getSettingsFilePath()
	if err != nil {
		return
	}

	locksDirPath, err := coreutils.GetJfrogLocksDir()
	if err != nil {
		return
	}
	unlockFunc, err := lock.CreateLock(filepath.Join(locksDirPath, transferSettingsLockFile))
	// Defer the lockFile.Unlock() function before throwing a possible error to avoid deadlock situations.
	defer func() {
		err = errors.Join(err, unlockFunc())
	}()
	if err != nil {
		return
	}

	err = errorutils.CheckError(os.WriteFile(filePath, bytesContent, 0600))
	return
}

func getSettingsFilePath() (string, error) {
	filePath, err := coreutils.GetJfrogTransferDir()
	if err != nil {
		return "", err
	}
	err = os.MkdirAll(filePath, 0777)
	if err != nil {
		return "", errorutils.CheckError(err)
	}

	filePath = filepath.Join(filePath, transferSettingsFile)
	return filePath, nil
}
