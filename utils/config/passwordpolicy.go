package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

// RTECO-2779: the password field may hold only a reference token.
// A plain password, an API key or an access token (JWT) in the password field breaks the policy.

// PasswordPolicy decides what happens when the password field holds anything other than a reference token.
type PasswordPolicy int

const (
	// PolicyOff skips the check.
	PolicyOff PasswordPolicy = iota
	// PolicyWarn logs a warning and lets the command go on.
	PolicyWarn
	// PolicyError fails the command.
	PolicyError
)

// PasswordAuthPolicy is the default policy. Moving to PolicyError is a one-line change, planned for the first release
// after June 30th 2027. Users can choose "warn" or "error" with the JFROG_CLI_PASSWORD_POLICY environment variable.
// PolicyOff can be set only in code, and the environment variable does not change it.
var PasswordAuthPolicy = PolicyWarn

// InputSource names where a password came from. It is used in the message and to warn once per source and server.
type InputSource string

const (
	FromFlag        InputSource = "flag"
	FromSavedConfig InputSource = "saved config"
)

// The message texts. Their names avoid words like "password" so that gosec does not take them for credentials (G101).
const (
	// deprecationWarning is logged under PolicyWarn.
	deprecationWarning = "--password accepts only a reference token. " +
		"Passwords and API keys are deprecated and will stop working on June 30th 2027. " +
		"Use a reference token, or use --access-token."
	// unsupportedError is returned under PolicyError. It has no date: the error stage starts after that date.
	unsupportedError = "--password accepts only a reference token. " +
		"Passwords and API keys are no longer supported. " +
		"Use a reference token, or use --access-token."
)

var (
	warnedPasswordPolicy = new(sync.Map)
	warnedInvalidPolicy  = new(sync.Map)
	notedWarnPolicy      = new(sync.Once)
)

// activePasswordPolicy returns the policy in force: PasswordAuthPolicy, unless the JFROG_CLI_PASSWORD_POLICY
// environment variable chooses "warn" or "error". PolicyOff set in code always wins.
func activePasswordPolicy() PasswordPolicy {
	if PasswordAuthPolicy == PolicyOff {
		return PolicyOff
	}
	value := os.Getenv(coreutils.PasswordPolicyEnv)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return PasswordAuthPolicy
	case "warn":
		notedWarnPolicy.Do(func() {
			log.Warn(fmt.Sprintf("%s=warn is temporary and will be removed in a future release. "+
				"Passwords and API keys will then fail.", coreutils.PasswordPolicyEnv))
		})
		return PolicyWarn
	case "error":
		return PolicyError
	default:
		if _, alreadyWarned := warnedInvalidPolicy.LoadOrStore(value, true); !alreadyWarned {
			log.Warn(fmt.Sprintf("Ignoring %s='%s': the accepted values are 'warn' and 'error'.", coreutils.PasswordPolicyEnv, value))
		}
		return PasswordAuthPolicy
	}
}

// EnforcePasswordPolicy checks that password is empty or a reference token.
// Under PolicyWarn it logs a warning once per source and server ID and returns nil.
// Under PolicyError it returns an error. Under PolicyOff it does nothing.
func EnforcePasswordPolicy(source InputSource, serverId, password string) error {
	if password == "" || IsReferenceToken(password) {
		return nil
	}
	return applyPasswordPolicy(source, serverId, func(text string) string {
		return passwordPolicyViolationMessage(source, serverId, text)
	})
}

// EnforceInteractivePasswordPolicy checks the password in interactive 'jf config add'. Unlike EnforcePasswordPolicy,
// a password that is not a reference token always fails the command, whatever the warn or error policy says,
// so nothing is saved. Only PolicyOff skips the check.
func EnforceInteractivePasswordPolicy(serverId, password string) error {
	if password == "" || IsReferenceToken(password) || PasswordAuthPolicy == PolicyOff {
		return nil
	}
	return errorutils.CheckErrorf("%s", passwordPolicyViolationMessage(FromFlag, serverId, unsupportedError))
}

// WarnIfPasswordPolicyViolated logs the password policy warning for a saved server, and never fails.
// Use it in commands that must keep working on such servers so users can fix them: config show, export and use.
func WarnIfPasswordPolicyViolated(details *ServerDetails) {
	if !violatesPasswordPolicy(details) || activePasswordPolicy() == PolicyOff {
		return
	}
	warnPasswordPolicyOnce(FromSavedConfig, details.ServerId, savedConfigViolationMessage(details, deprecationWarning))
}

func enforceSavedConfigPasswordPolicy(details *ServerDetails) error {
	if !violatesPasswordPolicy(details) {
		return nil
	}
	return applyPasswordPolicy(FromSavedConfig, details.ServerId, func(text string) string {
		return savedConfigViolationMessage(details, text)
	})
}

// applyPasswordPolicy acts on a violation. message builds the full message from the warning or the error text.
func applyPasswordPolicy(source InputSource, serverId string, message func(text string) string) error {
	switch activePasswordPolicy() {
	case PolicyOff:
		return nil
	case PolicyError:
		return errorutils.CheckErrorf("%s", message(unsupportedError))
	default:
		warnPasswordPolicyOnce(source, serverId, message(deprecationWarning))
		return nil
	}
}

func violatesPasswordPolicy(details *ServerDetails) bool {
	return details != nil && details.Password != "" && !IsReferenceToken(details.Password)
}

func passwordPolicyViolationMessage(source InputSource, serverId, text string) string {
	switch {
	case source == FromSavedConfig:
		return fmt.Sprintf("Server ID '%s' (saved config): %s", escapeControlCharacters(serverId), text)
	case serverId != "":
		return fmt.Sprintf("Server ID '%s': %s", escapeControlCharacters(serverId), text)
	default:
		return text
	}
}

// savedConfigViolationMessage adds the command that replaces the saved password, so users can fix the server.
func savedConfigViolationMessage(details *ServerDetails, text string) string {
	return passwordPolicyViolationMessage(FromSavedConfig, details.ServerId, text) + "\nTo fix it, run: " + passwordFixCommand(details)
}

// serviceUrlFlags lists the 'jf config add' flags for the service URLs, and the path that 'jf config add --url' adds to
// the platform URL when the flag is not given.
var serviceUrlFlags = []struct {
	flag        string
	defaultPath string
	url         func(*ServerDetails) string
}{
	{"--artifactory-url", "artifactory/", func(d *ServerDetails) string { return d.ArtifactoryUrl }},
	{"--distribution-url", "distribution/", func(d *ServerDetails) string { return d.DistributionUrl }},
	{"--xray-url", "xray/", func(d *ServerDetails) string { return d.XrayUrl }},
	{"--mission-control-url", "mc/", func(d *ServerDetails) string { return d.MissionControlUrl }},
	{"--pipelines-url", "pipelines/", func(d *ServerDetails) string { return d.PipelinesUrl }},
}

// passwordFixCommand returns the 'jf config add' command that saves the server again with an access token.
// --overwrite replaces the saved server, and 'jf config add --url' derives each service URL from the platform URL
// only when its flag is not given. So the command passes every service URL that differs from the derived one (every
// saved service URL when there is no platform URL), and the client certificate paths, to keep them.
// The server ID, URLs and paths come from the config file, which 'jf config import' can fill from someone else's
// token. So a value is printed only when it is a plain word in every shell (see commandWord), and never with the
// credentials a URL may hold. Otherwise the command shows a placeholder, such as <url>.
func passwordFixCommand(details *ServerDetails) string {
	args := []string{"jf", "config", "add", commandWord(details.ServerId, "<server-id>")}
	hasPlaceholder := args[3] == "<server-id>"
	addFlag := func(flag, value string) {
		word := commandWord(value, "<"+strings.TrimPrefix(flag, "--")+">")
		hasPlaceholder = hasPlaceholder || word != value
		args = append(args, flag, word)
	}
	switch {
	case details.Url != "":
		platformUrl := withoutUserInfo(details.Url)
		addFlag("--url", platformUrl)
		platformUrl = strings.TrimSuffix(platformUrl, "/") + "/"
		for _, service := range serviceUrlFlags {
			if serviceUrl := withoutUserInfo(service.url(details)); serviceUrl != "" && serviceUrl != platformUrl+service.defaultPath {
				addFlag(service.flag, serviceUrl)
			}
		}
	default:
		// With no platform URL, 'jf config add' derives no service URL, so every saved one is passed.
		for _, service := range serviceUrlFlags {
			if serviceUrl := withoutUserInfo(service.url(details)); serviceUrl != "" {
				addFlag(service.flag, serviceUrl)
			}
		}
	}
	if details.ClientCertPath != "" {
		addFlag("--client-cert-path", details.ClientCertPath)
	}
	if details.ClientCertKeyPath != "" {
		addFlag("--client-cert-key-path", details.ClientCertKeyPath)
	}
	command := strings.Join(append(args, "--access-token", "<token>", "--overwrite"), " ")
	if hasPlaceholder {
		command += "\nReplace <server-id>, <url> and the other <...> values with the saved ones, which 'jf config show' displays."
	}
	return command
}

// A value is printed in the command only if it is a plain word in a POSIX shell, cmd and PowerShell: letters, digits
// and _ . / : - only, and no leading - (which jf would read as a flag). Windows paths may also hold backslashes.
var (
	commandWordPattern        = regexp.MustCompile(`^[A-Za-z0-9_./:][A-Za-z0-9_./:-]*$`)
	windowsCommandWordPattern = regexp.MustCompile(`^[A-Za-z0-9_./:\\][A-Za-z0-9_./:\\-]*$`)
)

// commandWord returns value if it can be printed as is in a command, and placeholder otherwise.
func commandWord(value, placeholder string) string {
	pattern := commandWordPattern
	if runtime.GOOS == "windows" {
		pattern = windowsCommandWordPattern
	}
	if pattern.MatchString(value) {
		return value
	}
	return placeholder
}

// withoutUserInfo removes the user info part of a URL (a user name and password before the host), so they are not
// printed.
func withoutUserInfo(rawUrl string) string {
	parsed, err := url.Parse(rawUrl)
	if err != nil || parsed.User == nil {
		return rawUrl
	}
	parsed.User = nil
	return parsed.String()
}

// escapeControlCharacters returns value with its non-printable characters escaped, so a server ID from the config file
// cannot change how the message looks in the terminal.
func escapeControlCharacters(value string) string {
	if strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 {
		return value
	}
	quoted := strconv.Quote(value)
	return quoted[1 : len(quoted)-1]
}

func warnPasswordPolicyOnce(source InputSource, serverId, message string) {
	if _, alreadyWarned := warnedPasswordPolicy.LoadOrStore(string(source)+"\x00"+serverId, true); alreadyWarned {
		return
	}
	log.Warn(message)
}
