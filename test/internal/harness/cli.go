package harness

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
)

// CLIResult is the outcome of a one-shot CLI invocation.
type CLIResult struct {
	Stdout, Stderr string
	Code           int // -1 if the process could not run or was killed
}

// RunCLI runs the binary once with env and args.
func RunCLI(ctx context.Context, binary string, env []string, args ...string) CLIResult {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := CLIResult{Stdout: out.String(), Stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.Code = ee.ExitCode()
	default:
		res.Code = -1
		res.Stderr += "\n(harness: " + err.Error() + ")"
	}
	return res
}
