package acquire

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrOutOfMemory marks a process the kernel killed for memory, or work refused
// because too little is free.
var ErrOutOfMemory = errors.New("out of memory")

// Cgroup is the directory of a cgroup v2 group. The zero value, for hosts
// without one, reports no limit and no kills.
type Cgroup string

// OwnCgroup returns the gateway's cgroup, which its child processes share.
func OwnCgroup() Cgroup {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(raw)) {
		if group, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			return Cgroup(filepath.Join("/sys/fs/cgroup", group))
		}
	}
	return ""
}

// OOMKills returns how many processes of the group the kernel has killed for
// memory, or 0 when it does not say.
func (c Cgroup) OOMKills() int64 {
	kills, _ := c.value("memory.events", "oom_kill")
	return kills
}

// free returns the bytes processes can still take: what the host has left,
// swap included, within the group's own limit.
func (c Cgroup) free() int64 {
	free := int64(math.MaxInt64)
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		if available, ok := field(raw, "MemAvailable:"); ok {
			swap, _ := field(raw, "SwapFree:")
			free = (available + swap) * 1024
		}
	}
	limit, limited := c.value("memory.max", "")
	used, known := c.value("memory.current", "")
	if !limited || !known {
		return free
	}
	// Page cache counts as used but is dropped on demand.
	inactive, _ := c.value("memory.stat", "inactive_file")
	active, _ := c.value("memory.stat", "active_file")
	return min(free, max(0, limit-used+inactive+active))
}

// value reads one number of a cgroup file: the one after key, or the whole
// file when key is empty. "max" is not a number, so it reports false.
func (c Cgroup) value(file, key string) (int64, bool) {
	if c == "" {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(string(c), file))
	if err != nil {
		return 0, false
	}
	return field(raw, key)
}

func field(raw []byte, key string) (int64, bool) {
	for line := range bytes.Lines(raw) {
		fields := strings.Fields(string(line))
		if key != "" {
			if len(fields) < 2 || fields[0] != key {
				continue
			}
			fields = fields[1:]
		}
		if len(fields) == 0 {
			return 0, false
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		return n, err == nil
	}
	return 0, false
}

// npmInstallMemory is the least free memory an `npm install` is tried with.
// Large agents peak near 700 MB; this only refuses installs with no chance, so
// that the kernel does not kill a running agent to make room.
const npmInstallMemory = 384 << 20

// checkInstallMemory returns an ErrOutOfMemory when an install has no room.
func (c Cgroup) checkInstallMemory() error {
	free := c.free()
	if free >= npmInstallMemory {
		return nil
	}
	return fmt.Errorf("%w: installing the agent needs at least %d MB free and %d MB is; stop other agents or programs and try again",
		ErrOutOfMemory, npmInstallMemory>>20, free>>20)
}
