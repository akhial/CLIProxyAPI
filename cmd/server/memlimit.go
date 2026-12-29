package main

import (
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	log "github.com/sirupsen/logrus"
)

const (
	defaultCgroupV2MemoryMaxPath   = "/sys/fs/cgroup/memory.max"
	defaultCgroupV1MemoryLimitPath = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
	defaultProcMemInfoPath         = "/proc/meminfo"

	// defaultMemoryLimitRatio assigns 85% of a finite container cgroup memory limit
	// to Go's soft memory limit, leaving headroom for non-heap memory, stacks,
	// cgo/glibc allocations, and OS page cache.
	defaultMemoryLimitRatio = 0.85

	// minAutoMemoryLimitBytes prevents setting an overly restrictive soft limit in
	// tiny or misconfigured cgroups (128 MiB).
	minAutoMemoryLimitBytes = 128 << 20

	// maxReasonableMemoryLimitBytes filters out kernel sentinel values for uncapped
	// cgroups (e.g. cgroup v1 reporting ~9223372036854771712).
	maxReasonableMemoryLimitBytes = 1 << 50
)

// applyDefaultMemoryLimit automatically sets Go's soft memory limit (GOMEMLIMIT)
// to 85% of a finite Linux container cgroup memory limit when GOMEMLIMIT is not
// explicitly configured via the environment.
func applyDefaultMemoryLimit() {
	applyDefaultMemoryLimitWith(
		runtime.GOOS,
		os.LookupEnv,
		defaultCgroupV2MemoryMaxPath,
		defaultCgroupV1MemoryLimitPath,
		defaultProcMemInfoPath,
		debug.SetMemoryLimit,
	)
}

func applyDefaultMemoryLimitWith(
	goos string,
	lookupEnv func(string) (string, bool),
	v2Path, v1Path, memInfoPath string,
	setLimit func(int64) int64,
) (int64, bool) {
	if lookupEnv != nil {
		if raw, ok := lookupEnv("GOMEMLIMIT"); ok && strings.TrimSpace(raw) != "" {
			log.WithField("gomemlimit", strings.TrimSpace(raw)).Debug("GOMEMLIMIT already configured; skipping automatic cgroup memory limit")
			return 0, false
		}
	}
	if goos != "linux" {
		return 0, false
	}

	containerLimit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath)
	if !ok {
		return 0, false
	}

	softLimit, ok := computeSoftMemoryLimit(containerLimit, defaultMemoryLimitRatio)
	if !ok {
		log.WithFields(log.Fields{
			"source":                source,
			"container_limit_bytes": containerLimit,
			"min_limit_bytes":       minAutoMemoryLimitBytes,
		}).Debug("detected cgroup memory limit outside safe auto-GOMEMLIMIT bounds; skipping")
		return 0, false
	}

	if setLimit != nil {
		setLimit(softLimit)
	}
	log.WithFields(log.Fields{
		"source":                source,
		"container_limit_bytes": containerLimit,
		"gomemlimit_bytes":      softLimit,
		"ratio":                 defaultMemoryLimitRatio,
	}).Info("applied automatic GOMEMLIMIT from container cgroup memory limit")
	return softLimit, true
}

// detectCgroupMemoryLimitFromPaths inspects Linux cgroup v2 and v1 memory limit
// files and returns a finite container limit in bytes, its source ("cgroupv2" or
// "cgroupv1"), and whether a finite container limit was detected.
func detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath string) (int64, string, bool) {
	if v2Path != "" {
		if raw, errRead := os.ReadFile(v2Path); errRead == nil {
			text := strings.TrimSpace(string(raw))
			if strings.EqualFold(text, "max") {
				return 0, "", false
			}
			limit, errParse := strconv.ParseInt(text, 10, 64)
			if errParse != nil || limit <= 0 || limit >= maxReasonableMemoryLimitBytes {
				return 0, "", false
			}
			return limit, "cgroupv2", true
		}
	}

	if v1Path != "" {
		if raw, errRead := os.ReadFile(v1Path); errRead == nil {
			text := strings.TrimSpace(string(raw))
			limit, errParse := strconv.ParseInt(text, 10, 64)
			if errParse != nil || limit <= 0 || limit >= maxReasonableMemoryLimitBytes {
				return 0, "", false
			}
			if memInfoPath != "" {
				if memRaw, errMem := os.ReadFile(memInfoPath); errMem == nil {
					if memTotal, ok := parseProcMemTotal(string(memRaw)); ok && limit >= memTotal {
						return 0, "", false
					}
				}
			}
			return limit, "cgroupv1", true
		}
	}

	return 0, "", false
}

// computeSoftMemoryLimit computes Go's soft memory limit as a fraction of a finite
// container memory limit, enforcing minimum floor and upper sanity bounds.
func computeSoftMemoryLimit(containerLimit int64, ratio float64) (int64, bool) {
	if containerLimit < minAutoMemoryLimitBytes || containerLimit >= maxReasonableMemoryLimitBytes {
		return 0, false
	}
	if ratio <= 0 || ratio > 1 {
		return 0, false
	}
	softLimit := int64(float64(containerLimit) * ratio)
	if softLimit <= 0 {
		return 0, false
	}
	return softLimit, true
}

// parseProcMemTotal extracts MemTotal in bytes from /proc/meminfo contents.
func parseProcMemTotal(raw string) (int64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "MemTotal:"))
		if len(fields) == 0 {
			return 0, false
		}
		value, errParse := strconv.ParseInt(fields[0], 10, 64)
		if errParse != nil || value <= 0 {
			return 0, false
		}
		unit := ""
		if len(fields) > 1 {
			unit = strings.ToLower(fields[1])
		}
		switch unit {
		case "", "b":
			return value, true
		case "kb", "kib":
			if value > math.MaxInt64/1024 {
				return 0, false
			}
			return value * 1024, true
		case "mb", "mib":
			if value > math.MaxInt64/(1024*1024) {
				return 0, false
			}
			return value * 1024 * 1024, true
		case "gb", "gib":
			if value > math.MaxInt64/(1024*1024*1024) {
				return 0, false
			}
			return value * 1024 * 1024 * 1024, true
		default:
			return 0, false
		}
	}
	return 0, false
}
