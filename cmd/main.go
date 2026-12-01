package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/erikdubbelboer/gspt"
	"github.com/jetkvm/kvm"
	"github.com/jetkvm/kvm/internal/diagnostics"
	"github.com/jetkvm/kvm/internal/logging"
	"github.com/jetkvm/kvm/internal/native"
	"github.com/jetkvm/kvm/internal/supervisor"
)

var supervisorLogger = logging.GetSubsystemLogger("supervisor")

var (
	subcomponent string
)

func program() {
	subcomponentOverride := os.Getenv(supervisor.EnvSubcomponent)
	if subcomponentOverride != "" {
		subcomponent = subcomponentOverride
	}
	switch subcomponent {
	case "native":
		native.RunNativeProcess(os.Args[0])
	default:
		kvm.Main()
	}
}

func setProcTitle(status string) {
	if status != "" {
		status = " " + status
	}
	title := fmt.Sprintf("jetkvm: [supervisor]%s", status)
	gspt.SetProcTitle(title)
}

func main() {
	versionPtr := flag.Bool("version", false, "print version and exit")
	versionJSONPtr := flag.Bool("version-json", false, "print version as json and exit")
	flag.StringVar(&subcomponent, "subcomponent", "", "subcomponent to run")
	flag.Parse()

	if *versionPtr || *versionJSONPtr {
		versionData, err := kvm.GetVersionData(*versionJSONPtr)
		if err != nil {
			fmt.Printf("failed to get version data: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(string(versionData))
		return
	}

	childID := os.Getenv(supervisor.EnvChildID)
	switch childID {
	case "":
		doSupervise()
	case kvm.GetBuiltAppVersion():
		program()
	default:
		supervisorLogger.Fatal().
			Str("child_id", childID).
			Str("expected", kvm.GetBuiltAppVersion()).
			Msg("build version mismatch")
	}
}

// tailRingBuffer retains only the last maxBytes of child stdout/stderr in RAM
// so long-running devices on tmpfs (/tmp) never leak memory or exhaust flash.
type tailRingBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newTailRingBuffer(maxBytes int) *tailRingBuffer {
	return &tailRingBuffer{max: maxBytes}
}

func (r *tailRingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) >= r.max {
		r.buf = append(r.buf[:0], p[len(p)-r.max:]...)
		return len(p), nil
	}
	if overflow := len(r.buf) + len(p) - r.max; overflow > 0 {
		copy(r.buf, r.buf[overflow:])
		r.buf = r.buf[:len(r.buf)-overflow]
	}
	r.buf = append(r.buf, p...)
	return len(p), nil
}

func (r *tailRingBuffer) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]byte, len(r.buf))
	copy(out, r.buf)
	return out
}

const (
	supervisorLogTailBytes = 256 * 1024
	supervisorMaxDumps     = 5
)

// bestEffortWriter mirrors logs to stdout/stderr without aborting MultiWriter
// or triggering SIGPIPE in the child if the console/UART disappears.
type bestEffortWriter struct {
	w io.Writer
}

func (b bestEffortWriter) Write(p []byte) (int, error) {
	if b.w != nil {
		_, _ = b.w.Write(p)
	}
	return len(p), nil
}

func supervise() error {
	setProcTitle("")

	// check binary path
	binPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %w", err)
	}

	// check if binary is same as current binary
	if info, statErr := os.Stat(binPath); statErr != nil {
		return fmt.Errorf("failed to get executable info: %w", statErr)
		// check if binary is empty
	} else if info.Size() == 0 {
		return fmt.Errorf("binary is empty")
		// check if it's executable
	} else if info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("binary is not executable")
	}
	// run the child binary
	cmd := exec.Command(binPath)

	lastFilePath := filepath.Join(supervisor.ErrorDumpDir, supervisor.ErrorDumpLastFile)

	cmd.Env = append(os.Environ(), []string{
		fmt.Sprintf("%s=%s", supervisor.EnvChildID, kvm.GetBuiltAppVersion()),
		fmt.Sprintf("%s=%s", supervisor.EnvLastErrorPath, lastFilePath),
	}...)
	cmd.Args = os.Args

	logTail := newTailRingBuffer(supervisorLogTailBytes)

	// Mirror child output to the bounded in-memory tail buffer first, then to
	// stdout/stderr on a best-effort basis so a closed console never breaks logging.
	cmd.Stdout = io.MultiWriter(logTail, bestEffortWriter{w: os.Stdout})
	cmd.Stderr = io.MultiWriter(logTail, bestEffortWriter{w: os.Stderr})
	if startErr := cmd.Start(); startErr != nil {
		return fmt.Errorf("failed to start command: %w", startErr)
	}

	setProcTitle(fmt.Sprintf("started (pid=%d)", cmd.Process.Pid))

	go func() {
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGTERM)

		sig := <-sigChan
		_ = cmd.Process.Signal(sig)
	}()

	cmdErr := cmd.Wait()
	if cmdErr == nil {
		return nil
	}

	if exiterr, ok := cmdErr.(*exec.ExitError); ok {
		var dump bytes.Buffer
		dump.Write(logTail.Bytes())
		// Append crash info to the dump
		fmt.Fprintf(&dump, "\n=== SUPERVISOR CRASH INFO ===\n")
		fmt.Fprintf(&dump, "Timestamp: %s\n", time.Now().Format(time.RFC3339))
		fmt.Fprintf(&dump, "Exit Code: %d\n", exiterr.ExitCode())
		if ws, ok := exiterr.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				fmt.Fprintf(&dump, "Signal: %s\n", ws.Signal())
			}
		}

		// Log full system diagnostics
		diag := diagnostics.New(diagnostics.Options{Writer: &dump})
		diag.LogAll("supervisor_crash")

		createErrorDump(dump.Bytes())
		os.Exit(exiterr.ExitCode())
	}

	return nil
}

func isSymlinkTo(oldName, newName string) bool {
	file, err := os.Lstat(newName)
	if err != nil {
		return false
	}
	if file.Mode()&os.ModeSymlink != os.ModeSymlink {
		return false
	}
	target, err := os.Readlink(newName)
	if err != nil {
		return false
	}
	return target == oldName
}

func ensureSymlink(oldName, newName string) error {
	if isSymlinkTo(oldName, newName) {
		return nil
	}
	_ = os.Remove(newName)
	return os.Symlink(oldName, newName)
}

func pruneOldErrorDumps(dir string, keep int, protect string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var dumps []string
	for _, entry := range entries {
		name := entry.Name()
		if name == protect {
			continue
		}
		if strings.HasPrefix(name, "jetkvm-") && strings.HasSuffix(name, ".log") {
			dumps = append(dumps, name)
		}
	}
	sort.Strings(dumps)
	maxOthers := keep - 1
	if protect == "" {
		maxOthers = keep
	}
	if maxOthers < 0 {
		maxOthers = 0
	}
	for len(dumps) > maxOthers {
		_ = os.Remove(filepath.Join(dir, dumps[0]))
		dumps = dumps[1:]
	}
}

func ensureErrorDumpDir() error {
	// TODO: check if the directory is writable
	f, err := os.Stat(supervisor.ErrorDumpDir)
	if err == nil && f.IsDir() {
		return nil
	}
	if err := os.MkdirAll(supervisor.ErrorDumpDir, 0755); err != nil {
		return fmt.Errorf("failed to create error dump directory: %w", err)
	}
	return nil
}

func createErrorDump(data []byte) {
	fileName := fmt.Sprintf(
		supervisor.ErrorDumpTemplate,
		time.Now().Format("20060102-150405"),
	)

	// check if the directory exists
	if err := ensureErrorDumpDir(); err != nil {
		supervisorLogger.Error().Err(err).Msg("failed to ensure error dump directory")
		return
	}

	filePath := filepath.Join(supervisor.ErrorDumpDir, fileName)
	if err := os.WriteFile(filePath, data, 0600); err != nil {
		supervisorLogger.Error().Err(err).Msg("failed to write error dump")
		return
	}

	supervisorLogger.Info().Str("path", filePath).Msg("error dump saved")

	lastFilePath := filepath.Join(supervisor.ErrorDumpDir, supervisor.ErrorDumpLastFile)

	if err := ensureSymlink(filePath, lastFilePath); err != nil {
		supervisorLogger.Error().Err(err).Msg("failed to create symlink")
		return
	}

	pruneOldErrorDumps(supervisor.ErrorDumpDir, supervisorMaxDumps, fileName)
}

func doSupervise() {
	err := supervise()
	if err == nil {
		return
	}
}
