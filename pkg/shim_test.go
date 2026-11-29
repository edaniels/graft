package graft

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.viam.com/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/edaniels/graft/errors"
	graftv1 "github.com/edaniels/graft/gen/proto/graft/v1"
)

// argRecorderScript is a fake executable that writes each of its arguments to $ARGS_FILE, each followed
// by a NUL byte.
const argRecorderScript = `#!/bin/sh
for arg in "$@"; do
	printf '%s\0' "$arg"
done > "$ARGS_FILE"
`

// shimTestEnv holds the directories and files a shim test runs with.
type shimTestEnv struct {
	shimDir  string
	fakeDir  string
	argsFile string
}

// makeShimTestEnv writes the shim for cmdName and fake graft and sudo executables into directories whose
// paths contain spaces, and returns their locations.
func makeShimTestEnv(t *testing.T, cmdName string) shimTestEnv {
	t.Helper()

	root := filepath.Join(t.TempDir(), "dir with spaces")
	env := shimTestEnv{
		shimDir:  filepath.Join(root, "shims"),
		fakeDir:  filepath.Join(root, "fakes"),
		argsFile: filepath.Join(root, "args"),
	}
	test.That(t, os.MkdirAll(env.shimDir, 0o755), test.ShouldBeNil)
	test.That(t, os.MkdirAll(env.fakeDir, 0o755), test.ShouldBeNil)

	for _, fakeName := range []string{"graft", sudoCommandName} {
		fakePath := filepath.Join(env.fakeDir, fakeName)
		test.That(t, os.WriteFile(fakePath, []byte(argRecorderScript), 0o755), test.ShouldBeNil) //nolint:gosec // fake must be executable
	}

	shimCommand(t.Context(), env.shimDir, cmdName)

	return env
}

// runShim runs the shim for cmdName under shellPath from workDir with args, and returns the arguments the fake
// target received.
func runShim(t *testing.T, env shimTestEnv, shellPath, cmdName, workDir string, args ...string) []string {
	t.Helper()

	shimArgs := append([]string{filepath.Join(env.shimDir, cmdName)}, args...)
	cmd := exec.CommandContext(t.Context(), shellPath, shimArgs...)
	cmd.Dir = workDir
	cmd.Env = []string{
		"_GC_LOCAL_PATH=" + env.fakeDir + ":/usr/bin:/bin",
		"_GC_SHIMS_PATH=" + env.shimDir,
		"GRAFT_SESSION=1234",
		"ARGS_FILE=" + env.argsFile,
	}
	output, err := cmd.CombinedOutput()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, string(output), test.ShouldBeEmpty)

	return readRecordedArgs(t, env.argsFile)
}

// readRecordedArgs returns the arguments argRecorderScript wrote to argsFile.
func readRecordedArgs(t *testing.T, argsFile string) []string {
	t.Helper()

	recorded, err := os.ReadFile(argsFile)
	test.That(t, err, test.ShouldBeNil)

	return strings.Split(strings.TrimSuffix(string(recorded), "\x00"), "\x00")
}

// findShellPaths returns the paths of the named shells that are installed, logging each one that is not.
func findShellPaths(t *testing.T, names ...string) []string {
	t.Helper()

	paths := make([]string, 0, len(names))

	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Logf("shell %s is not installed and is not tested", name)

			continue
		}

		paths = append(paths, path)
	}

	return paths
}

// fakeRunCommandServer is a graft service that records the StartCommand of each RunCommand stream and then
// fails the stream.
type fakeRunCommandServer struct {
	graftv1.UnimplementedGraftServiceServer

	startCommands chan *graftv1.StartCommand
}

func (s *fakeRunCommandServer) RunCommand(stream graftv1.GraftService_RunCommandServer) error {
	req, err := stream.Recv()
	if err != nil {
		return errors.Wrap(err)
	}

	s.startCommands <- req.GetStart()

	return errors.Wrap(status.Error(codes.Unavailable, "fake server only records commands"))
}

// sendShimmedArguments sends shimmedArgs through RunShimmedCommand and returns the arguments the daemon
// receives.
func sendShimmedArguments(t *testing.T, shimmedArgs []string) []string {
	t.Helper()

	server := &fakeRunCommandServer{startCommands: make(chan *graftv1.StartCommand, 1)}
	client, _ := newTestLocalClient(t, server)

	_, err := client.RunShimmedCommand(t.Context(), "remote-tool", shimmedArgs, 1234, "/", false)
	test.That(t, status.Code(err), test.ShouldEqual, codes.Unavailable)

	return (<-server.startCommands).GetArguments()
}

// runRemoteCommand runs recorderPath with the arguments RunShimmedCommand sends for shimmedArgs in
// remoteShellPath the way the remote daemon does, and returns the arguments recorderPath received.
func runRemoteCommand(t *testing.T, remoteShellPath, recorderPath string, shimmedArgs []string) []string {
	t.Helper()

	argsFile := filepath.Join(t.TempDir(), "remote-args")
	daemonArgs := sendShimmedArguments(t, shimmedArgs)
	wrappedCmd := makeCommandWrappedInShell(remoteShellPath, "", recorderPath, daemonArgs, false, "")
	cmd := exec.CommandContext(t.Context(), wrappedCmd[0], wrappedCmd[1:]...) //nolint:gosec // test helper
	cmd.Env = []string{"PATH=/usr/bin:/bin", "ARGS_FILE=" + argsFile}
	output, err := cmd.CombinedOutput()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, string(output), test.ShouldBeEmpty)

	return readRecordedArgs(t, argsFile)
}

func TestShimmedCmdPreservesArgumentsThroughRemoteShell(t *testing.T) {
	recorderPath := filepath.Join(t.TempDir(), "recorder")
	test.That(t, os.WriteFile(recorderPath, []byte(argRecorderScript), 0o755), test.ShouldBeNil) //nolint:gosec // fake must be executable

	argCases := []struct {
		name string
		args []string
	}{
		{name: "plain", args: []string{"a", "b"}},
		{name: "spaces", args: []string{"a b", "  leading and double  spaces "}},
		{name: "quotes", args: []string{"it's", `say "hi"`}},
		{name: "shell syntax", args: []string{"$HOME", "`id`", "$(id)", "a;b", "a|b", "a&b", "<in", ">out", "#c", "!x"}},
		{name: "globs", args: []string{"*", "?", "[ab]", "{a,b}", "~", "^x"}},
		{name: "backslashes", args: []string{`a\b`, `\`, `\\n`, `\`, " ; touch pwned ; "}},
		{name: "control whitespace", args: []string{"a\tb", "a\nb", "a\rb", "a\vb", "a\fb", "\n", "\t\n\r", "a\n\n\tb", "\xff\xfe\t'x\n"}},
		{name: "empty", args: []string{"", "a", ""}},
		{name: "equals", args: []string{"=ls", "a=b"}},
		{name: "unicode", args: []string{"héllo wörld", "naïve €5"}},
		{name: "unicode whitespace", args: []string{
			"a\xc2\xa0b", "$HOME\xc2\xa0x", "\xc2\xa0`id`", "a\xe2\x80\xa8b", "a\xe3\x80\x80b", "a\xc2\x85b",
		}},
		{name: "invalid utf8", args: []string{"\xff", "a\xc3", "\xe2\x82 b"}},
		{name: "leading dash", args: []string{"-n", "--flag=x y", "--", "-h", "--help", "--pid=1"}},
		{name: "long", args: []string{strings.Repeat("a b'\"$`\\\t", 3000)}},
	}

	invocations := []struct {
		name       string
		cmdName    string
		leadingArg []string
	}{
		{name: "direct", cmdName: "remote-tool"},
		{name: "sudo", cmdName: sudoCommandName, leadingArg: []string{"remote-tool"}},
	}

	shimShellPaths := findShellPaths(t, "sh", "dash", "bash", "zsh")
	test.That(t, shimShellPaths, test.ShouldNotBeEmpty)

	remoteShellPaths := findShellPaths(t, "bash", "zsh")
	test.That(t, remoteShellPaths, test.ShouldNotBeEmpty)

	for _, shimShellPath := range shimShellPaths {
		for _, remoteShellPath := range remoteShellPaths {
			for _, invocation := range invocations {
				for _, tc := range argCases {
					subtestName := strings.Join([]string{
						filepath.Base(shimShellPath), filepath.Base(remoteShellPath), invocation.name, tc.name,
					}, " ")
					t.Run(subtestName, func(t *testing.T) {
						env := makeShimTestEnv(t, invocation.cmdName)
						shimCommand(t.Context(), env.shimDir, "remote-tool")

						shimArgs := slices.Concat(invocation.leadingArg, tc.args)
						recorded := runShim(t, env, shimShellPath, invocation.cmdName, env.fakeDir, shimArgs...)
						separatorIndex := slices.Index(recorded, "--")
						test.That(t, separatorIndex, test.ShouldBeGreaterThan, 0)

						remoteArgs := runRemoteCommand(t, remoteShellPath, recorderPath, recorded[separatorIndex+1:])

						test.That(t, remoteArgs, test.ShouldResemble, tc.args)
					})
				}
			}
		}
	}
}

func TestShimmedCmdPassesCwdWithSpaces(t *testing.T) {
	env := makeShimTestEnv(t, "remote-tool")
	workDir := filepath.Join(env.shimDir, "..", "work dir")
	test.That(t, os.MkdirAll(workDir, 0o755), test.ShouldBeNil)
	resolvedWorkDir, err := filepath.EvalSymlinks(workDir)
	test.That(t, err, test.ShouldBeNil)

	recorded := runShim(t, env, "/bin/sh", "remote-tool", workDir)

	test.That(t, recorded, test.ShouldResemble, []string{
		"run-shimmed-argv",
		"--pid=1234",
		"--cwd=" + resolvedWorkDir,
		"--cmd=remote-tool",
		"--",
	})
}

func TestShimmedSudoCmdPassesThroughUnshimmedCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "no arguments", args: nil},
		{name: "argument with spaces", args: []string{"echo", "a b"}},
		{name: "leading flag", args: []string{"-u", "root", "echo", "a b"}},
		{name: "empty command", args: []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := makeShimTestEnv(t, sudoCommandName)

			recorded := runShim(t, env, "/bin/sh", sudoCommandName, env.fakeDir, tc.args...)

			expected := tc.args
			if expected == nil {
				expected = []string{""}
			}

			test.That(t, recorded, test.ShouldResemble, expected)
		})
	}
}
