//go:build !darwin && !linux

package command

import (
	"context"
	"fmt"
	"runtime"

	"github.com/imalimin/mass/internal/resource"
)

type platformState struct{}

func (r *Runner) closePlatform() error { return nil }

func (r *Runner) executePlatform(context.Context, string, string, []string, resource.CommandOptions, int) (resource.CommandOutput, error) {
	return resource.CommandOutput{}, fmt.Errorf("run_command is not supported on %s", runtime.GOOS)
}
