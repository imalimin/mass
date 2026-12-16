//go:build android

package command

import (
	"context"
	"fmt"
	"runtime"
	"sync"

	"github.com/imalimin/mass/internal/resource"
)

type platformState struct {
	mu sync.Mutex
	vm *androidVMManager
}

func (r *Runner) closePlatform() error {
	r.platform.mu.Lock()
	vm := r.platform.vm
	r.platform.vm = nil
	r.platform.mu.Unlock()
	if vm != nil {
		return vm.Close()
	}
	return nil
}

func (r *Runner) executePlatform(ctx context.Context, workspace, name string, args []string, opts resource.CommandOptions, maxOutput int) (resource.CommandOutput, error) {
	if runtime.GOARCH != "arm64" {
		return resource.CommandOutput{}, fmt.Errorf("Android run_command QEMU VM only supports arm64 (current arch: %s)", runtime.GOARCH)
	}
	vm := r.ensureAndroidVM()
	return vm.Execute(ctx, workspace, name, args, opts, maxOutput)
}

func (r *Runner) ensureAndroidVM() *androidVMManager {
	r.platform.mu.Lock()
	defer r.platform.mu.Unlock()
	if r.platform.vm == nil {
		r.platform.vm = newAndroidVMManager(androidVMConfig{
			NativeLibDir:  r.cfg.AndroidNativeLibDir,
			VMDir:         r.cfg.AndroidVMDir,
			WorkspaceRoot: r.cfg.WorkspaceRoot,
			SkillRoot:     r.cfg.AndroidSkillRoot,
			MemoryMB:      r.cfg.AndroidVMMemoryMB,
			IdleTimeout:   r.cfg.AndroidVMIdle,
			Logger:        r.logger(),
		})
	}
	return r.platform.vm
}
