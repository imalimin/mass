package command

import (
	"fmt"
	"os"
	"strings"
)

// LinuxRuntimeEnv describes the detected Linux host/container runtime environment.
type LinuxRuntimeEnv string

const (
	LinuxEnvHost       LinuxRuntimeEnv = "host"
	LinuxEnvContainer  LinuxRuntimeEnv = "container"
	LinuxEnvKubernetes LinuxRuntimeEnv = "kubernetes"
)

func (e LinuxRuntimeEnv) IsContainer() bool {
	return e == LinuxEnvKubernetes || e == LinuxEnvContainer
}

// DetectLinuxRuntimeEnv identifies whether the process runs in a Kubernetes Pod,
// another Linux container, or directly on a Linux host/VM.
func DetectLinuxRuntimeEnv() LinuxRuntimeEnv {
	return detectLinuxEnvFrom(os.Getenv, os.Stat, os.ReadFile)
}

func detectLinuxEnvFrom(
	getenv func(string) string,
	stat func(string) (os.FileInfo, error),
	readFile func(string) ([]byte, error),
) LinuxRuntimeEnv {
	if strings.TrimSpace(getenv("KUBERNETES_SERVICE_HOST")) != "" {
		return LinuxEnvKubernetes
	}
	if _, err := stat("/var/run/secrets/kubernetes.io/serviceaccount"); err == nil {
		return LinuxEnvKubernetes
	}
	if _, err := stat("/.dockerenv"); err == nil {
		return LinuxEnvContainer
	}
	if _, err := stat("/run/.containerenv"); err == nil {
		return LinuxEnvContainer
	}
	if raw, err := readFile("/proc/1/cgroup"); err == nil {
		lower := strings.ToLower(string(raw))
		if strings.Contains(lower, "kubepods") {
			return LinuxEnvKubernetes
		}
		for _, marker := range []string{"docker", "containerd", "podman", "lxc", "crio"} {
			if strings.Contains(lower, marker) {
				return LinuxEnvContainer
			}
		}
	}
	return LinuxEnvHost
}

func formatBwrapMissingError(env LinuxRuntimeEnv) error {
	switch env {
	case LinuxEnvKubernetes:
		return fmt.Errorf("Linux run_command sandbox requires bubblewrap in Kubernetes Pod (bwrap not found in PATH): install bubblewrap in the container image, or explicitly opt out with tools.command.linux_sandbox=%s (%s=%s) if Pod-level isolation is acceptable", LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	case LinuxEnvContainer:
		return fmt.Errorf("Linux run_command sandbox requires bubblewrap in container (bwrap not found in PATH): install bubblewrap in the container image, or explicitly opt out with tools.command.linux_sandbox=%s (%s=%s)", LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	default:
		return fmt.Errorf("Linux run_command sandbox requires bubblewrap on host (bwrap not found in PATH): install bubblewrap (e.g. apt-get install -y bubblewrap) or explicitly disable with tools.command.linux_sandbox=%s (%s=%s)", LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	}
}

func formatBwrapUnavailableError(env LinuxRuntimeEnv, detail string) error {
	switch env {
	case LinuxEnvKubernetes:
		return fmt.Errorf("bubblewrap (bwrap) cannot start sandbox namespaces in Kubernetes Pod (%s): allow unprivileged user namespaces (e.g. securityContext.procMount=Unmasked or unrestricted userns/AppArmor profile), or explicitly set tools.command.linux_sandbox=%s/%s (%s=%s) if Pod boundary alone is intended", detail, LinuxSandboxAuto, LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	case LinuxEnvContainer:
		return fmt.Errorf("bubblewrap (bwrap) cannot start sandbox namespaces in container (%s): enable unprivileged user namespaces (and proc mounting if needed), or explicitly set tools.command.linux_sandbox=%s/%s (%s=%s)", detail, LinuxSandboxAuto, LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	default:
		return fmt.Errorf("bubblewrap (bwrap) cannot start sandbox namespaces on Linux host (%s): enable unprivileged user namespaces (e.g. kernel.unprivileged_userns_clone=1 or Ubuntu AppArmor bwrap profile) or explicitly set tools.command.linux_sandbox=%s (%s=%s)", detail, LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	}
}
