package macosnet

import (
	"bytes"
	"context"
	"os/exec"
)

// systemHost runs commands on this Mac.
type systemHost struct{}

func (systemHost) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.CombinedOutput()
}
