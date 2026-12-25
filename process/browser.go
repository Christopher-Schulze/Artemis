package process

// dependency-authority: owned Chromium launch requires the boundary adapter's
// canonical AcquisitionAuthority approval before process start.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Christopher-Schulze/Artemis/network"
	"github.com/Christopher-Schulze/Artemis/platform"
)

const (
	defaultStartupTimeout      = 30 * time.Second
	defaultShutdownTimeout     = 5 * time.Second
	defaultOutputLimit         = 256 * 1024
	profileLeaseName           = ".artemis-profile.lock"
	policyHostResolverRule     = "MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"
	macAppCodeSignCloneFeature = "MacAppCodeSignClone"
)

// DependencyAuthorizer is the boundary adapter supplied by the Artemis
// runtime. Artemis deliberately does not import Artemis internals.
type DependencyAuthorizer interface {
	Authorize(ctx context.Context, artifact, version, path string) error
}

// ChildProcessRegistrar is the narrow boundary used to attach the owned
// Chromium child to the host runtime's external-process governor.
type ChildProcessRegistrar interface {
	RegisterChild(pid int, name string) (func(), error)
}

// AdmittedChildProcessRegistrar receives the existing launch grant when the
// embedding host binds durable CPU ownership to the Chromium process group.
type AdmittedChildProcessRegistrar interface {
	RegisterAdmittedChild(context.Context, int, string) (func(), error)
}

// SandboxPolicy controls whether Chromium's OS sandbox must remain enabled.
type SandboxPolicy string

const (
	SandboxRequired SandboxPolicy = "required"
	SandboxDisabled SandboxPolicy = "disabled"
)

// LaunchConfig configures one owned Chromium process.
type LaunchConfig struct {
	BinaryPath                     string
	UserDataDir                    string
	Headless                       bool
	ExtraArgs                      []string
	StartupTimeout                 time.Duration
	ShutdownTimeout                time.Duration
	OutputLimit                    int
	AllowPrivateNetworks           bool
	AllowedPorts                   []int
	PolicyProxyURL                 string
	Sandbox                        SandboxPolicy
	ResourceBudget                 ResourceBudget
	PolicyDecisionSink             network.DecisionSink
	ResourceSink                   ResourceSink
	DependencyAuthorizer           DependencyAuthorizer
	Artifact                       string
	ArtifactVersion                string
	RequireDependencyAuthorization bool
	ChildProcessRegistrar          ChildProcessRegistrar
	CPUAdmission                   CPUAdmission
	RequireCPUAdmission            bool
	CPUCount                       int
	CPUAffinity                    []int
	resourceSampler                resourceSampler
	// NetworkPolicy supplies the complete browser egress contract when configured.
	NetworkPolicy *network.PolicyConfig
	// AdBlock filters subresource requests; nil installs the
	// embedded base blocklist. Blocking is on by default.
	AdBlock network.RequestFilter
	// DisableAdBlock turns ad/tracker blocking off (setting).
	DisableAdBlock bool
}

// Browser owns a launched Chromium process and its disposable profile.
type Browser struct {
	mu              sync.RWMutex
	cmd             *exec.Cmd
	endpoint        string
	profileDir      string
	profileLease    string
	removeProfile   bool
	socketDir       string // Chromium's own directory outside a temporary profile
	shutdown        time.Duration
	output          *cappedOutput
	done            chan struct{}
	processDone     chan struct{}
	ready           chan struct{}
	waitErr         error
	terminalErr     error
	closing         bool
	closeOnce       sync.Once
	closeErr        error
	cleanupOnce     sync.Once
	cleanupErr      error
	unregisterChild func()
	releaseCPU      func() error
	cpuAffinity     platform.ProbeResult
	warnings        []string
	// cpuBreaches counts CPU samples above the budget in a row; only supervise touches it.
	cpuBreaches int
}

// Launch starts Chromium with an isolated loopback CDP endpoint.
func Launch(ctx context.Context, config LaunchConfig) (browser *Browser, returnErr error) {
	if ctx == nil {
		return nil, invalidConfig("context required")
	}
	normalized, binary, err := normalizeLaunchConfig(config)
	if err != nil {
		return nil, err
	}
	if normalized.RequireDependencyAuthorization {
		artifact := normalized.Artifact
		if artifact == "" {
			artifact = "chromium"
		}
		if authorizeErr := normalized.DependencyAuthorizer.Authorize(ctx, artifact, normalized.ArtifactVersion, binary.Path); authorizeErr != nil {
			return nil, &Error{Code: ErrorLaunchFailed, Op: "authorize Chromium", Err: authorizeErr}
		}
	}
	ctx, releaseCPU, err := reserveLaunchCPU(ctx, normalized)
	if err != nil {
		return nil, err
	}
	cpuTransferred := false
	defer func() {
		if releaseCPU != nil && !cpuTransferred {
			returnErr = errors.Join(returnErr, releaseCPU())
		}
	}()
	profileDir, removeProfile, profileLease, err := prepareProfile(ctx, normalized.UserDataDir)
	if err != nil {
		return nil, err
	}
	browser, cpuTransferred, err = startProcess(ctx, normalized, binary, profileDir, profileLease, removeProfile, releaseCPU)
	if err != nil && !cpuTransferred {
		err = errors.Join(err, releaseProfileLease(profileLease))
		if removeProfile {
			err = errors.Join(err, os.RemoveAll(profileDir))
		}
	}
	return browser, err
}

func normalizeLaunchConfig(config LaunchConfig) (LaunchConfig, Binary, error) {
	if config.CPUCount < 0 || config.CPUCount > 65536 || len(config.CPUAffinity) > 65536 || (config.CPUCount > 0 && len(config.CPUAffinity) > config.CPUCount) {
		return LaunchConfig{}, Binary{}, invalidConfig("bounded CPU count must contain the requested affinity set")
	}
	config.CPUAffinity = append([]int(nil), config.CPUAffinity...)
	if config.StartupTimeout == 0 {
		config.StartupTimeout = defaultStartupTimeout
	}
	if config.ShutdownTimeout == 0 {
		config.ShutdownTimeout = defaultShutdownTimeout
	}
	if config.OutputLimit == 0 {
		config.OutputLimit = defaultOutputLimit
	}
	if config.Sandbox == "" {
		config.Sandbox = SandboxRequired
	}
	if config.RequireDependencyAuthorization && (config.DependencyAuthorizer == nil || strings.TrimSpace(config.ArtifactVersion) == "") {
		return LaunchConfig{}, Binary{}, invalidConfig("dependency authorizer and artifact version are required")
	}
	if config.Sandbox != SandboxRequired && config.Sandbox != SandboxDisabled {
		return LaunchConfig{}, Binary{}, invalidConfig(fmt.Sprintf("invalid sandbox policy %q", config.Sandbox))
	}
	config.ResourceBudget.applyDefaults()
	if err := config.ResourceBudget.validate(); err != nil {
		return LaunchConfig{}, Binary{}, invalidConfig(err.Error())
	}
	if config.resourceSampler == nil {
		config.resourceSampler = newResourceSampler()
	}
	if config.StartupTimeout < 0 || config.ShutdownTimeout < 0 || config.OutputLimit < 1024 {
		return LaunchConfig{}, Binary{}, invalidConfig("timeouts must be positive and output limit must be at least 1024 bytes")
	}
	for _, arg := range config.ExtraArgs {
		name := strings.SplitN(arg, "=", 2)[0]
		switch name {
		case "--remote-debugging-port", "--remote-debugging-address", "--remote-debugging-pipe", "--user-data-dir",
			"--proxy-server", "--proxy-bypass-list", "--proxy-pac-url", "--proxy-auto-detect", "--no-proxy-server",
			"--host-resolver-rules", "--enable-quic", "--disable-quic", "--no-sandbox", "--disable-setuid-sandbox":
			return LaunchConfig{}, Binary{}, invalidConfig(fmt.Sprintf("reserved Chromium flag %q", name))
		}
	}
	for _, port := range config.AllowedPorts {
		if port < 1 || port > 65535 {
			return LaunchConfig{}, Binary{}, invalidConfig(fmt.Sprintf("invalid allowed port %d", port))
		}
	}
	config.AllowedPorts = append([]int(nil), config.AllowedPorts...)
	if err := validatePolicyProxyURL(config.PolicyProxyURL); err != nil {
		return LaunchConfig{}, Binary{}, err
	}
	binary, err := DiscoverBinary(config.BinaryPath)
	if err != nil {
		return LaunchConfig{}, Binary{}, err
	}
	return config, binary, nil
}

func validatePolicyProxyURL(raw string) error {
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return invalidConfig("policy proxy must be an origin-only loopback HTTP URL")
	}
	host := parsed.Hostname()
	port, portErr := strconv.Atoi(parsed.Port())
	if (host != "127.0.0.1" && host != "::1") || portErr != nil || port < 1 || port > 65535 {
		return invalidConfig("policy proxy must use a loopback IP and explicit valid port")
	}
	return nil
}

func invalidConfig(message string) error {
	return &Error{Code: ErrorInvalidConfig, Op: "validate launch config", Err: errors.New(message)}
}

func prepareProfile(ctx context.Context, configured string) (string, bool, string, error) {
	if configured != "" {
		return prepareConfiguredProfile(ctx, configured)
	}
	dir, err := os.MkdirTemp("", "artemis-chromium-")
	if err != nil {
		return "", false, "", &Error{Code: ErrorLaunchFailed, Op: "create profile", Err: err}
	}
	lease, err := acquireProfileLease(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", false, "", err
	}
	return dir, true, lease, nil
}

func prepareConfiguredProfile(ctx context.Context, configured string) (string, bool, string, error) {
	abs, err := filepath.Abs(configured)
	if err != nil {
		return "", false, "", invalidConfig(fmt.Sprintf("profile path: %v", err))
	}
	if mkdirErr := os.MkdirAll(abs, 0o700); mkdirErr != nil {
		return "", false, "", &Error{Code: ErrorLaunchFailed, Op: "create configured profile", Err: mkdirErr}
	}
	if err := RecoverOrphanedProfile(ctx, abs); err != nil {
		return "", false, "", &Error{Code: ErrorLaunchFailed, Op: "recover orphaned profile", Err: err}
	}
	lease, err := acquireProfileLease(abs)
	if err != nil {
		return "", false, "", err
	}
	if _, err := os.Stat(filepath.Join(abs, "DevToolsActivePort")); err == nil {
		_ = releaseProfileLease(lease)
		return "", false, "", invalidConfig("configured profile already exposes an active DevTools endpoint")
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = releaseProfileLease(lease)
		return "", false, "", &Error{Code: ErrorLaunchFailed, Op: "inspect configured profile", Err: err}
	}
	return abs, false, lease, nil
}

func acquireProfileLease(profileDir string) (string, error) {
	lease := filepath.Clean(filepath.Join(profileDir, profileLeaseName))
	file, err := os.OpenFile(lease, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", invalidConfig(fmt.Sprintf("profile %q is already leased", profileDir))
		}
		return "", &Error{Code: ErrorLaunchFailed, Op: "acquire profile lease", Err: err}
	}
	identity, err := newProfileLease()
	if err != nil {
		return "", errors.Join(&Error{Code: ErrorLaunchFailed, Op: "describe profile lease", Err: err}, file.Close(), os.Remove(lease))
	}
	if _, err := file.Write(identity.encode()); err != nil {
		return "", errors.Join(&Error{Code: ErrorLaunchFailed, Op: "write profile lease", Err: err}, file.Close(), os.Remove(lease))
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(lease)
		return "", &Error{Code: ErrorLaunchFailed, Op: "close profile lease", Err: err}
	}
	return lease, nil
}

func releaseProfileLease(lease string) error {
	if lease == "" {
		return nil
	}
	err := os.Remove(lease)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// dependency-authority-flow: Launch authorizes binary.Path before delegating
// the actual process start to this boundary helper.
func startProcess(ctx context.Context, config LaunchConfig, binary Binary, profileDir, profileLease string, removeProfile bool, releaseCPU func() error) (*Browser, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, &Error{Code: ErrorCancelled, Op: "start", Err: err}
	}
	args := chromiumArgs(config, profileDir)
	cmd := newProcessCommand(ctx, binary.Path, profileDir, removeProfile, args)
	if profileLease != "" {
		// The browser and every helper inherit the lease token, which proves to a
		// later recovery that they belong to this lease.
		lease, err := readProfileLease(profileLease)
		if err != nil {
			return nil, false, &Error{Code: ErrorLaunchFailed, Op: "read profile lease", Err: err}
		}
		cmd.Env = browserEnvironment(lease)
	}
	cmd.WaitDelay = config.ShutdownTimeout
	ConfigureProcessGroup(cmd)
	output := newCappedOutput(config.OutputLimit)
	cmd.Stdout = output
	cmd.Stderr = output
	browser := &Browser{
		cmd: cmd, profileDir: profileDir, profileLease: profileLease, removeProfile: removeProfile,
		shutdown: config.ShutdownTimeout, output: output, done: make(chan struct{}), processDone: make(chan struct{}), ready: make(chan struct{}),
		releaseCPU: releaseCPU,
	}
	if config.Sandbox == SandboxDisabled {
		browser.warnings = []string{"Chromium sandbox is disabled by explicit policy"}
	}
	proof, startErr := platform.RunCPUAffinity(ctx, config.CPUAffinity, func(execCtx context.Context) error {
		if err := execCtx.Err(); err != nil {
			return err
		}
		return cmd.Start()
	})
	browser.cpuAffinity = proof
	if startErr != nil {
		if cmd.Process != nil {
			browser.startLifetime(ctx, config)
			return nil, true, errors.Join(startErr, browser.Close())
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, &Error{Code: ErrorCancelled, Op: "start", Err: errors.Join(startErr, ctxErr)}
		}
		return nil, false, &Error{Code: ErrorLaunchFailed, Op: "start", Err: startErr}
	}
	if err := recordLeaseBrowserGroup(profileLease, cmd.Process.Pid); err != nil {
		browser.startLifetime(ctx, config)
		return nil, true, &Error{Code: ErrorLaunchFailed, Op: "record browser group in profile lease", Err: errors.Join(err, browser.Close())}
	}
	if config.ChildProcessRegistrar != nil {
		var cleanup func()
		var err error
		name := filepath.Base(binary.Path)
		if registrar, ok := config.ChildProcessRegistrar.(AdmittedChildProcessRegistrar); ok {
			cleanup, err = registrar.RegisterAdmittedChild(ctx, cmd.Process.Pid, name)
		} else {
			cleanup, err = config.ChildProcessRegistrar.RegisterChild(cmd.Process.Pid, name)
		}
		if err != nil {
			browser.startLifetime(ctx, config)
			return nil, true, &Error{Code: ErrorLaunchFailed, Op: "register Chromium process", Err: errors.Join(err, browser.Close())}
		}
		if cleanup != nil {
			browser.unregisterChild = cleanup
		}
	}
	browser.startLifetime(ctx, config)
	endpoint, err := browser.waitForEndpoint(ctx, config.StartupTimeout)
	if err != nil {
		return nil, true, errors.Join(err, browser.Close())
	}
	browser.mu.Lock()
	browser.endpoint = endpoint
	if removeProfile {
		browser.socketDir = singletonSocketDir(profileDir)
	}
	browser.mu.Unlock()
	close(browser.ready)
	return browser, true, nil
}

func (b *Browser) startLifetime(ctx context.Context, config LaunchConfig) {
	go b.wait()
	go b.supervise(ctx, config)
}

// CPUAffinity reports the actual process-start path, not a platform guess.
func (b *Browser) CPUAffinity() platform.ProbeResult { return b.cpuAffinity }

func chromiumArgs(config LaunchConfig, profileDir string) []string {
	args := []string{
		"--remote-debugging-port=0",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-sync",
		"--metrics-recording-only",
		"--password-store=basic",
		"--use-mock-keychain",
		// Hide automation-driven Blink surface (navigator.webdriver et al.).
		"--disable-blink-features=AutomationControlled",
		// Containers (CI runners, Docker) ship a tiny /dev/shm; without this
		// Chrome renderer hangs before CDP readiness. Harmless on desktops.
		"--disable-dev-shm-usage",
	}
	if config.Headless {
		// headless=new keeps real GPU/WebGL available on desktops. On hosts
		// without a GPU Chrome degrades to SwiftShader on its own; forcing
		// --disable-gpu would leak the SwiftShader fingerprint and burn CPU.
		args = append(args, "--headless=new")
	}
	if config.Sandbox == SandboxDisabled {
		args = append(args, "--no-sandbox")
	}
	if config.PolicyProxyURL != "" {
		args = append(args,
			"--proxy-server="+config.PolicyProxyURL,
			"--proxy-bypass-list=<-loopback>",
			"--host-resolver-rules="+policyHostResolverRule,
			"--disable-quic",
			// WebRTC would send UDP past the proxy and show the real address.
			"--webrtc-ip-handling-policy=disable_non_proxied_udp",
		)
	}
	args = append(args, mergeDisableFeatures(config.ExtraArgs)...)
	return append(args, "about:blank")
}

func mergeDisableFeatures(extraArgs []string) []string {
	features := make([]string, 0)
	seen := make(map[string]struct{})
	merged := make([]string, 0, len(extraArgs)+1)
	disableIndex := -1
	for index := 0; index < len(extraArgs); index++ {
		arg := extraArgs[index]
		switch {
		case arg == "--disable-features":
			if disableIndex < 0 {
				disableIndex = len(merged)
				merged = append(merged, "")
			}
			if index+1 < len(extraArgs) && !strings.HasPrefix(extraArgs[index+1], "--") {
				appendDisableFeatures(&features, seen, extraArgs[index+1])
				index++
			}
		case strings.HasPrefix(arg, "--disable-features="):
			if disableIndex < 0 {
				disableIndex = len(merged)
				merged = append(merged, "")
			}
			appendDisableFeatures(&features, seen, strings.TrimPrefix(arg, "--disable-features="))
		default:
			merged = append(merged, arg)
		}
	}
	appendDisableFeatures(&features, seen, macAppCodeSignCloneFeature)
	disableArg := "--disable-features=" + strings.Join(features, ",")
	if disableIndex < 0 {
		return append(merged, disableArg)
	}
	merged[disableIndex] = disableArg
	return merged
}

func appendDisableFeatures(features *[]string, seen map[string]struct{}, raw string) {
	for _, feature := range strings.Split(raw, ",") {
		feature = strings.TrimSpace(feature)
		if feature == "" {
			continue
		}
		if _, exists := seen[feature]; exists {
			continue
		}
		seen[feature] = struct{}{}
		*features = append(*features, feature)
	}
}

func (b *Browser) wait() {
	err := b.cmd.Wait()
	b.mu.Lock()
	b.waitErr = err
	unregisterChild := b.unregisterChild
	b.mu.Unlock()
	if unregisterChild != nil {
		unregisterChild()
	}
	close(b.processDone)
}

func (b *Browser) supervise(ctx context.Context, config LaunchConfig) {
	ticker := time.NewTicker(config.ResourceBudget.SampleInterval)
	defer ticker.Stop()
	timeout := time.NewTimer(config.ResourceBudget.SessionTimeout)
	defer timeout.Stop()
	ctxDone := ctx.Done()
	timeoutC := timeout.C
	readyC := (<-chan struct{})(b.ready)
	sampleC := ticker.C
	for {
		select {
		case <-b.processDone:
			b.reapHelpers()
			b.cleanup()
			close(b.done)
			return
		case <-ctxDone:
			b.setTerminalError(&Error{Code: ErrorCancelled, Op: "supervise running browser", Err: context.Cause(ctx)})
			b.terminateAfterFailure()
			ctxDone = nil
			timeoutC = nil
			readyC = nil
			sampleC = nil
		case <-timeoutC:
			b.setTerminalError(&Error{Code: ErrorResourceBudget, Op: "supervise running browser", Err: fmt.Errorf("session timeout %s exceeded", config.ResourceBudget.SessionTimeout)})
			b.terminateAfterFailure()
			ctxDone = nil
			timeoutC = nil
			readyC = nil
			sampleC = nil
		case <-readyC:
			readyC = nil
			if !b.sampleAndEnforce(config, false) {
				ctxDone = nil
				timeoutC = nil
				sampleC = nil
			}
		case <-sampleC:
			if readyC != nil {
				continue
			}
			if !b.sampleAndEnforce(config, true) {
				ctxDone = nil
				timeoutC = nil
				sampleC = nil
			}
		}
	}
}

func (b *Browser) sampleAndEnforce(config LaunchConfig, enforceBudget bool) bool {
	usage, err := config.resourceSampler(b.cmd.Process.Pid, b.profileDir)
	if err != nil {
		select {
		case <-b.processDone:
			return true
		default:
		}
		b.setTerminalError(&Error{Code: ErrorResourceBudget, Op: "sample browser resources", Err: err})
		b.terminateAfterFailure()
		return false
	}
	if config.ResourceSink != nil {
		if err := config.ResourceSink(usage); err != nil {
			b.setTerminalError(&Error{Code: ErrorDiagnostics, Op: "record browser resources", Err: err})
			b.terminateAfterFailure()
			return false
		}
	}
	if !enforceBudget {
		return true
	}
	if err := config.ResourceBudget.exceeded(usage); err != nil {
		b.setTerminalError(&Error{Code: ErrorResourceBudget, Op: "enforce browser resources", Err: err})
		b.terminateAfterFailure()
		return false
	}
	if err := config.ResourceBudget.cpuExceeded(usage); err != nil {
		b.cpuBreaches++
		if b.cpuBreaches < cpuBudgetSustainedSamples {
			return true
		}
		b.setTerminalError(&Error{Code: ErrorResourceBudget, Op: "enforce browser resources", Err: fmt.Errorf("%w in %d samples in a row", err, b.cpuBreaches)})
		b.terminateAfterFailure()
		return false
	}
	b.cpuBreaches = 0
	return true
}

func (b *Browser) setTerminalError(err error) {
	b.mu.Lock()
	if b.terminalErr == nil && !b.closing {
		b.terminalErr = err
	}
	b.mu.Unlock()
}

func (b *Browser) terminateAfterFailure() {
	if err := b.terminate(); err != nil {
		b.mu.Lock()
		b.terminalErr = errors.Join(b.terminalErr, err)
		b.mu.Unlock()
	}
}

// reapHelpers ends the browser's helper processes after its main process
// exited. After a crash they are killed at once. A graceful close lets them
// finish for a bounded time and then kills the rest, so the profile is
// released only when no browser process can still write into it.
func (b *Browser) reapHelpers() {
	b.mu.RLock()
	closing := b.closing
	b.mu.RUnlock()
	ended := func(within time.Duration) bool {
		for deadline := time.Now().Add(within); ProcessGroupAlive(b.cmd.Process); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				return false
			}
		}
		return true
	}
	if closing && ended(min(b.shutdown/2, helperExitWait)) {
		return
	}
	_ = SignalProcessGroup(b.cmd.Process, syscall.SIGKILL)
	// A killed process needs a moment to end, and the profile is released next.
	ended(helperExitWait)
}

// helperExitWait bounds how long a graceful close waits for helper processes.
const helperExitWait = 2 * time.Second

func (b *Browser) waitForEndpoint(ctx context.Context, timeout time.Duration) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	activePort := filepath.Join(b.profileDir, "DevToolsActivePort")
	for {
		endpoint, err := readEndpoint(activePort)
		if err == nil {
			return endpoint, nil
		}
		select {
		case <-b.processDone:
			if terminal := b.terminalError(); terminal != nil {
				return "", terminal
			}
			return "", &Error{Code: ErrorBrowserCrash, Op: "await readiness", Err: fmt.Errorf("process exited: %v; output: %s", b.WaitError(), b.Output())}
		case <-waitCtx.Done():
			select {
			case <-b.processDone:
				if terminal := b.terminalError(); terminal != nil {
					return "", terminal
				}
				return "", &Error{Code: ErrorBrowserCrash, Op: "await readiness", Err: fmt.Errorf("process exited: %v; output: %s", b.WaitError(), b.Output())}
			default:
			}
			code := ErrorLaunchTimeout
			if ctx.Err() != nil {
				code = ErrorCancelled
			}
			return "", &Error{Code: code, Op: "await readiness", Err: fmt.Errorf("%w; output: %s", waitCtx.Err(), b.Output())}
		case <-ticker.C:
		}
	}
}

// TerminationCause reports why Artemis itself terminated Chromium (resource
// budget, session timeout, failed sampling), or nil when it did not.
func (b *Browser) TerminationCause() error {
	return b.terminalError()
}

func (b *Browser) terminalError() error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.terminalErr
}

func readEndpoint(path string) (string, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		return "", fmt.Errorf("malformed DevToolsActivePort")
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid DevTools port %q", lines[0])
	}
	pathPart := strings.TrimSpace(lines[1])
	if !strings.HasPrefix(pathPart, "/devtools/browser/") {
		return "", fmt.Errorf("invalid browser endpoint path %q", pathPart)
	}
	endpoint := url.URL{Scheme: "ws", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Path: pathPart}
	return endpoint.String(), nil
}

// Endpoint returns the loopback browser WebSocket endpoint.
func (b *Browser) PID() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.cmd == nil || b.cmd.Process == nil {
		return 0
	}
	return b.cmd.Process.Pid
}

func (b *Browser) Endpoint() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.endpoint
}

// ProfileDir returns the process profile directory.
func (b *Browser) ProfileDir() string {
	return b.profileDir
}

// Output returns bounded recent Chromium diagnostics.
func (b *Browser) Output() string {
	return b.output.String()
}

// Warnings returns immutable launch-policy warnings requiring operator visibility.
func (b *Browser) Warnings() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]string(nil), b.warnings...)
}

// Done closes when Chromium exits.
func (b *Browser) Done() <-chan struct{} {
	return b.done
}

// Exited closes as soon as the Chromium process and its guardian have exited.
// Done remains the stronger signal that profile cleanup has also completed.
func (b *Browser) Exited() <-chan struct{} {
	return b.processDone
}

// Signal forwards a signal to the owned Chromium process. Signal(0) probes the
// launcher, and os.Kill stops its entire owned group, including Chromium and
// helpers, without waiting for the graceful shutdown path.
func (b *Browser) Signal(signal os.Signal) error {
	if b == nil {
		return errors.New("browser process is nil")
	}
	if signal == nil {
		return errors.New("browser process signal is nil")
	}
	b.mu.RLock()
	cmd := b.cmd
	b.mu.RUnlock()
	if cmd == nil || cmd.Process == nil {
		return errors.New("browser process is not running")
	}
	if signal == os.Kill {
		return SignalProcessGroup(cmd.Process, syscall.SIGKILL)
	}
	return cmd.Process.Signal(signal)
}

// WaitError returns Chromium's terminal process result after Done closes.
func (b *Browser) WaitError() error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.waitErr
}

// Err classifies an unexpected terminal process exit after startup.
func (b *Browser) Err() error {
	select {
	case <-b.done:
	default:
		return nil
	}
	b.mu.RLock()
	err := b.waitErr
	terminalErr := b.terminalErr
	cleanupErr := b.cleanupErr
	closing := b.closing
	b.mu.RUnlock()
	if terminalErr != nil {
		return errors.Join(terminalErr, cleanupErr)
	}
	if closing {
		return cleanupErr
	}
	if err == nil {
		err = errors.New("process exited unexpectedly")
	}
	return &Error{Code: ErrorBrowserCrash, Op: "supervise running browser", Err: errors.Join(fmt.Errorf("%w; output: %s", err, b.Output()), cleanupErr)}
}

// Close terminates the owned process group and removes owned profile state.
func (b *Browser) Close() error {
	b.closeOnce.Do(func() {
		b.closeErr = b.close()
	})
	return b.closeErr
}

func (b *Browser) close() error {
	b.mu.Lock()
	b.closing = true
	b.mu.Unlock()
	result := b.terminate()
	select {
	case <-b.done:
		result = errors.Join(result, b.cleanupErr)
	case <-time.After(b.shutdown):
		result = errors.Join(result, fmt.Errorf("wait for Chromium cleanup: timeout"))
	}
	return result
}

func (b *Browser) cleanup() {
	b.cleanupOnce.Do(func() {
		var result error
		if err := b.settleCPU(); err != nil {
			b.cleanupErr = err
			return
		}
		activePort := filepath.Join(b.profileDir, "DevToolsActivePort")
		if err := os.Remove(activePort); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove DevTools endpoint file: %w", err))
		}
		if err := releaseProfileLease(b.profileLease); err != nil {
			result = errors.Join(result, fmt.Errorf("release profile lease: %w", err))
		}
		if b.removeProfile {
			if err := removeSingletonSocket(b.socketDir); err != nil {
				result = errors.Join(result, fmt.Errorf("remove Chromium instance socket: %w", err))
			}
			if err := os.RemoveAll(b.profileDir); err != nil {
				result = errors.Join(result, fmt.Errorf("remove Chromium profile: %w", err))
			}
		}
		b.cleanupErr = result
	})
}

// singletonSocketDir returns the directory that Chromium creates in the system
// temporary directory for its instance socket. Only the link in the profile
// names it, and Chromium deletes that link long before the directory.
func singletonSocketDir(profileDir string) string {
	socket, err := os.Readlink(filepath.Join(profileDir, singletonSocketName))
	if err != nil || !filepath.IsAbs(socket) || filepath.Base(socket) != singletonSocketName {
		return ""
	}
	return filepath.Dir(socket)
}

const singletonSocketName = "SingletonSocket"

// removeSingletonSocket removes what a killed Chromium leaves in dir. Plain
// removals: a directory with anything else in it stays.
func removeSingletonSocket(dir string) error {
	if dir == "" {
		return nil
	}
	var result error
	for _, path := range []string{filepath.Join(dir, singletonSocketName), filepath.Join(dir, "SingletonCookie"), dir} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

// unsavedTerminationGrace bounds the graceful phase of a browser that has
// nothing to save: one that never became ready, or one whose temporary profile
// is deleted right after its exit. Chromium can ignore SIGTERM while it starts
// and otherwise takes about five seconds to write a profile.
const unsavedTerminationGrace = 250 * time.Millisecond

// ExitGrace returns how long a requested exit may take before the browser is
// killed. Only a kept profile is worth the full limit.
func (b *Browser) ExitGrace(limit time.Duration) time.Duration {
	if b.removeProfile {
		return min(limit, unsavedTerminationGrace)
	}
	return limit
}

func (b *Browser) terminationGrace() time.Duration {
	select {
	case <-b.ready:
		return b.ExitGrace(b.shutdown)
	default:
		return min(b.shutdown, unsavedTerminationGrace)
	}
}

func (b *Browser) terminate() error {
	select {
	case <-b.processDone:
		return nil
	default:
		if err := SignalProcessGroup(b.cmd.Process, syscall.SIGTERM); err != nil {
			return fmt.Errorf("terminate Chromium process group: %w", err)
		}
		timer := time.NewTimer(b.terminationGrace())
		select {
		case <-b.processDone:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil
		case <-timer.C:
			if err := SignalProcessGroup(b.cmd.Process, syscall.SIGKILL); err != nil {
				return fmt.Errorf("kill Chromium process group: %w", err)
			}
		}
	}

	timer := time.NewTimer(b.shutdown)
	defer timer.Stop()
	select {
	case <-b.processDone:
		return nil
	case <-timer.C:
		if err := b.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill Chromium process: %w", err)
		}
	}

	timer2 := time.NewTimer(b.shutdown)
	defer timer2.Stop()
	select {
	case <-b.processDone:
		return nil
	case <-timer2.C:
		return fmt.Errorf("chromium process %d did not exit after SIGKILL", b.cmd.Process.Pid)
	}
}
