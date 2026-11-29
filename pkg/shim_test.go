package graft

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.viam.com/test"
)

// argRecorderScript is a fake executable that writes each of its arguments on its own line to $ARGS_FILE.
const argRecorderScript = `#!/bin/sh
for arg in "$@"; do
	printf '%s\n' "$arg"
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

	shimCommand(context.Background(), env.shimDir, cmdName)

	return env
}

// runShim runs the shim for cmdName from workDir with args, and returns the arguments the fake target received.
func runShim(t *testing.T, env shimTestEnv, cmdName, workDir string, args ...string) []string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), filepath.Join(env.shimDir, cmdName), args...) //nolint:gosec // test helper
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

	recorded, err := os.ReadFile(env.argsFile)
	test.That(t, err, test.ShouldBeNil)

	return strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
}

func TestShimmedCmdPassesCwdWithSpaces(t *testing.T) {
	env := makeShimTestEnv(t, "remote-tool")
	workDir := filepath.Join(env.shimDir, "..", "work dir")
	test.That(t, os.MkdirAll(workDir, 0o755), test.ShouldBeNil)
	resolvedWorkDir, err := filepath.EvalSymlinks(workDir)
	test.That(t, err, test.ShouldBeNil)

	recorded := runShim(t, env, "remote-tool", workDir)

	test.That(t, recorded, test.ShouldResemble, []string{
		"run-shimmed-cmd",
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

			recorded := runShim(t, env, sudoCommandName, env.fakeDir, tc.args...)

			expected := tc.args
			if expected == nil {
				expected = []string{""}
			}

			test.That(t, recorded, test.ShouldResemble, expected)
		})
	}
}
