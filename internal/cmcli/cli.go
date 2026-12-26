package cmcli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const Version = "0.5.1-libcm"

// Main executes the cm CLI and returns a POSIX exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "--version", "-V":
		fmt.Fprintf(stdout, "cm %s (engine=libcm)\n", Version)
		return 0
	case "--help", "-h", "help":
		printUsage(stdout)
		return 0
	case "run":
		return runCLI(args[1:], stdin, stdout, stderr)
	case "stats":
		return runStatsCLI(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Unknown subcommand: %s\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  cm run [--workspace DIR] [--apply] [--verbose] [--max-output BYTES] [--timeout MS] <code | ->")
	fmt.Fprintln(w, "  cm stats [--days N] [--json]")
	fmt.Fprintln(w, "  cm --version")
}

type RunArgs struct {
	Workspace  string
	Apply      bool
	Verbose    bool
	MaxOutput  int
	TimeoutMS  int64
	CodeArg    string
	HasCodeArg bool
}

func ParseRunArgs(args []string) (RunArgs, error) {
	var out RunArgs
	seen := make(map[string]struct{})
	mark := func(name string) error {
		if _, ok := seen[name]; ok {
			return fmt.Errorf("repeated or conflicting flag: %s", name)
		}
		seen[name] = struct{}{}
		return nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if out.HasCodeArg {
			return RunArgs{}, fmt.Errorf("unexpected argument after script")
		}
		switch {
		case arg == "--workspace" || arg == "--cwd":
			if err := mark("workspace"); err != nil {
				return RunArgs{}, err
			}
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return RunArgs{}, fmt.Errorf("workspace requires a directory value")
			}
			i++
			out.Workspace = args[i]
		case strings.HasPrefix(arg, "--workspace=") || strings.HasPrefix(arg, "--cwd="):
			if err := mark("workspace"); err != nil {
				return RunArgs{}, err
			}
			value := strings.SplitN(arg, "=", 2)[1]
			if value == "" {
				return RunArgs{}, fmt.Errorf("workspace requires a directory value")
			}
			out.Workspace = value
		case arg == "--apply":
			if err := mark("apply"); err != nil {
				return RunArgs{}, err
			}
			out.Apply = true
		case arg == "--verbose" || arg == "-v":
			if err := mark("verbose"); err != nil {
				return RunArgs{}, err
			}
			out.Verbose = true
		case arg == "--max-output":
			if err := mark("max-output"); err != nil {
				return RunArgs{}, err
			}
			if i+1 >= len(args) {
				return RunArgs{}, fmt.Errorf("max-output requires a byte value")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				return RunArgs{}, fmt.Errorf("max-output requires a positive decimal byte value")
			}
			out.MaxOutput = n
		case strings.HasPrefix(arg, "--max-output="):
			if err := mark("max-output"); err != nil {
				return RunArgs{}, err
			}
			n, err := strconv.Atoi(strings.TrimPrefix(arg, "--max-output="))
			if err != nil || n <= 0 {
				return RunArgs{}, fmt.Errorf("max-output requires a positive decimal byte value")
			}
			out.MaxOutput = n
		case arg == "--timeout":
			if err := mark("timeout"); err != nil {
				return RunArgs{}, err
			}
			if i+1 >= len(args) {
				return RunArgs{}, fmt.Errorf("timeout requires a millisecond value")
			}
			i++
			n, err := strconv.ParseInt(args[i], 10, 64)
			if err != nil || n <= 0 {
				return RunArgs{}, fmt.Errorf("timeout requires a positive decimal millisecond value")
			}
			out.TimeoutMS = n
		case strings.HasPrefix(arg, "--timeout="):
			if err := mark("timeout"); err != nil {
				return RunArgs{}, err
			}
			n, err := strconv.ParseInt(strings.TrimPrefix(arg, "--timeout="), 10, 64)
			if err != nil || n <= 0 {
				return RunArgs{}, fmt.Errorf("timeout requires a positive decimal millisecond value")
			}
			out.TimeoutMS = n
		case arg == "":
			return RunArgs{}, fmt.Errorf("script must not be empty")
		case arg == "-":
			out.CodeArg = arg
			out.HasCodeArg = true
		case strings.HasPrefix(arg, "-"):
			return RunArgs{}, fmt.Errorf("unknown flag")
		default:
			out.CodeArg = arg
			out.HasCodeArg = true
		}
	}

	if _, ok := seen["max-output"]; ok {
		if _, err := resolveOutputCap(out.MaxOutput); err != nil {
			return RunArgs{}, err
		}
	}
	if _, ok := seen["timeout"]; ok {
		if _, err := resolveTimeout(out.TimeoutMS); err != nil {
			return RunArgs{}, err
		}
	}
	return out, nil
}

func ResolveWorkspace(flagWS string) (string, error) {
	if flagWS != "" {
		return canonicalWorkspace(flagWS)
	}

	cwd, err := canonicalWorkingDir()
	if err != nil {
		return "", err
	}
	selected := ResolveWorkspaceFrom(
		"",
		os.Getenv("CODEMODE_WORKSPACE"),
		cwd,
		os.Getenv("PLUGIN_ROOT"),
		os.Getenv("PWD"),
	)
	return canonicalWorkspace(selected)
}

func canonicalWorkingDir() (string, error) {
	pwd, hadPWD := os.LookupEnv("PWD")
	if err := os.Unsetenv("PWD"); err != nil {
		return "", fmt.Errorf("cannot ignore PWD: %w", err)
	}

	cwd, getwdErr := os.Getwd()
	var restoreErr error
	if hadPWD {
		restoreErr = os.Setenv("PWD", pwd)
	} else {
		restoreErr = os.Unsetenv("PWD")
	}
	if getwdErr != nil {
		return "", fmt.Errorf("cannot determine current directory: %w", getwdErr)
	}
	if restoreErr != nil {
		return "", fmt.Errorf("cannot restore PWD: %w", restoreErr)
	}
	return canonicalWorkspace(cwd)
}

func canonicalWorkspace(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("workspace is empty")
	}
	if !filepath.IsAbs(path) {
		cwd, err := canonicalWorkingDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(cwd, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("cannot canonicalize workspace: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("cannot canonicalize workspace: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("cannot inspect workspace: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace is not a directory")
	}
	return filepath.Clean(canonical), nil
}

func canonicalOrClean(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(p)
}

func ResolveWorkspaceFrom(flagWS, envWS, currentDir, pluginRoot, envPWD string) string {
	if flagWS != "" {
		return flagWS
	}
	if envWS != "" {
		return envWS
	}
	if pluginRoot != "" {
		curC := canonicalOrClean(currentDir)
		prC := canonicalOrClean(pluginRoot)
		if curC == prC || strings.HasPrefix(curC, prC+string(os.PathSeparator)) {
			if envPWD != "" {
				if st, err := os.Stat(envPWD); err == nil && st.IsDir() {
					if canonicalOrClean(envPWD) != prC {
						return envPWD
					}
				}
			}
		}
	}
	return currentDir
}

func sanitizeRunEnvironment(workspace string) error {
	for _, key := range []string{"CODEMODE_WORKSPACE", "PLUGIN_ROOT"} {
		if err := os.Unsetenv(key); err != nil {
			return fmt.Errorf("cannot sanitize environment: %w", err)
		}
	}
	if err := os.Setenv("PWD", workspace); err != nil {
		return fmt.Errorf("cannot sanitize environment: %w", err)
	}
	return nil
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	parsed, err := ParseRunArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, "cm: invalid arguments")
		fmt.Fprintln(stderr, err)
		printUsage(stderr)
		return 2
	}
	if !parsed.HasCodeArg {
		fmt.Fprintln(stderr, "Missing JS code argument (or '-' for stdin).")
		return 2
	}

	ws, err := ResolveWorkspace(parsed.Workspace)
	if err != nil {
		fmt.Fprintf(stderr, "cm: %v\n", err)
		return 1
	}
	if err := sanitizeRunEnvironment(ws); err != nil {
		fmt.Fprintf(stderr, "cm: %v\n", err)
		return 1
	}

	code := parsed.CodeArg
	if code == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintf(stderr, "failed to read stdin: %v\n", err)
			return 1
		}
		code = string(raw)
	}

	res := Execute(ExecuteOptions{
		Workspace: ws,
		Code:      code,
		Apply:     parsed.Apply,
		Verbose:   parsed.Verbose,
		MaxOutput: parsed.MaxOutput,
		TimeoutMS: parsed.TimeoutMS,
	})

	recordTelemetryBestEffort(res.Telemetry)

	fmt.Fprintln(stdout, res.Output)
	if res.IsError {
		return 1
	}
	return 0
}
