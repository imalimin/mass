package core

import (
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	// DefaultCgroupMemoryRatio is the fraction of a Linux cgroup memory limit
	// assigned to Go's soft memory limit (leaving headroom for OS and subprocesses).
	DefaultCgroupMemoryRatio = 0.75
	// DefaultBenchMemoryLimitBytes is the conservative fallback Go memory soft
	// limit used by mass-bench when no finite cgroup limit is detected.
	DefaultBenchMemoryLimitBytes int64 = 4 << 30

	defaultCgroupV2MemoryMax = "/sys/fs/cgroup/memory.max"
	defaultCgroupV1MemoryMax = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
	// Linux cgroup v1 reports an unconstrained limit near math.MaxInt64 (typically
	// 0x7ffffffffffff000); treat anything >= 1 PiB as unconstrained.
	maxFiniteCgroupBytes int64 = 1 << 50
)

// MemoryLimitResult describes the outcome of ApplyMemoryLimit.
type MemoryLimitResult struct {
	Applied     bool
	LimitBytes  int64
	Source      string // "explicit", "cgroup_v2", "cgroup_v1", "fallback", or ""
	CgroupBytes int64
}

// ParseByteSize parses a positive byte-size string such as "4GiB", "512MiB",
// "4G", "2048M", or plain decimal bytes.
func ParseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty byte size")
	}
	upper := strings.ToUpper(s)
	var mult int64 = 1
	var numPart string
	switch {
	case strings.HasSuffix(upper, "TIB"):
		mult = 1 << 40
		numPart = s[:len(s)-3]
	case strings.HasSuffix(upper, "GIB"):
		mult = 1 << 30
		numPart = s[:len(s)-3]
	case strings.HasSuffix(upper, "MIB"):
		mult = 1 << 20
		numPart = s[:len(s)-3]
	case strings.HasSuffix(upper, "KIB"):
		mult = 1 << 10
		numPart = s[:len(s)-3]
	case strings.HasSuffix(upper, "TB"):
		mult = 1 << 40
		numPart = s[:len(s)-2]
	case strings.HasSuffix(upper, "GB"):
		mult = 1 << 30
		numPart = s[:len(s)-2]
	case strings.HasSuffix(upper, "MB"):
		mult = 1 << 20
		numPart = s[:len(s)-2]
	case strings.HasSuffix(upper, "KB"):
		mult = 1 << 10
		numPart = s[:len(s)-2]
	case strings.HasSuffix(upper, "T"):
		mult = 1 << 40
		numPart = s[:len(s)-1]
	case strings.HasSuffix(upper, "G"):
		mult = 1 << 30
		numPart = s[:len(s)-1]
	case strings.HasSuffix(upper, "M"):
		mult = 1 << 20
		numPart = s[:len(s)-1]
	case strings.HasSuffix(upper, "K"):
		mult = 1 << 10
		numPart = s[:len(s)-1]
	case strings.HasSuffix(upper, "B"):
		mult = 1
		numPart = s[:len(s)-1]
	default:
		numPart = s
	}
	numPart = strings.TrimSpace(numPart)
	n, err := strconv.ParseInt(numPart, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	if n > (1<<62)/mult {
		return 0, fmt.Errorf("byte size %q overflows int64", raw)
	}
	return n * mult, nil
}

// ApplyMemoryLimit configures Go's runtime soft memory limit (debug.SetMemoryLimit)
// using the precedence: explicit argument > Linux cgroup v2/v1 (75%) > fallbackBytes.
// When explicit is empty, no finite cgroup limit is detected, and fallbackBytes <= 0,
// the runtime memory limit is left unchanged.
func ApplyMemoryLimit(explicit string, fallbackBytes int64) (MemoryLimitResult, error) {
	res, err := resolveMemoryLimit(explicit, fallbackBytes, defaultCgroupV2MemoryMax, defaultCgroupV1MemoryMax)
	if err != nil || !res.Applied {
		return res, err
	}
	debug.SetMemoryLimit(res.LimitBytes)
	return res, nil
}

func resolveMemoryLimit(explicit string, fallbackBytes int64, v2Path, v1Path string) (MemoryLimitResult, error) {
	if strings.TrimSpace(explicit) != "" {
		n, err := ParseByteSize(explicit)
		if err != nil {
			return MemoryLimitResult{}, err
		}
		return MemoryLimitResult{
			Applied:    true,
			LimitBytes: n,
			Source:     "explicit",
		}, nil
	}
	if cgBytes, src, ok := detectCgroupMemoryLimit(v2Path, v1Path); ok {
		limit := int64(float64(cgBytes) * DefaultCgroupMemoryRatio)
		if limit > 0 {
			return MemoryLimitResult{
				Applied:     true,
				LimitBytes:  limit,
				Source:      src,
				CgroupBytes: cgBytes,
			}, nil
		}
	}
	if fallbackBytes > 0 {
		return MemoryLimitResult{
			Applied:    true,
			LimitBytes: fallbackBytes,
			Source:     "fallback",
		}, nil
	}
	return MemoryLimitResult{}, nil
}

func detectCgroupMemoryLimit(v2Path, v1Path string) (int64, string, bool) {
	if n, ok := readFiniteCgroupLimit(v2Path); ok {
		return n, "cgroup_v2", true
	}
	if n, ok := readFiniteCgroupLimit(v1Path); ok {
		return n, "cgroup_v1", true
	}
	return 0, "", false
}

func readFiniteCgroupLimit(path string) (int64, bool) {
	if path == "" {
		return 0, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	text := strings.TrimSpace(string(raw))
	if text == "" || strings.EqualFold(text, "max") {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 || n >= maxFiniteCgroupBytes {
		return 0, false
	}
	return n, true
}
