// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2026 Canonical Ltd
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License version 3 as
 * published by the Free Software Foundation.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 *
 */

// Package nvidia provides helpers to set up the NVIDIA character device
// nodes on the host.
package nvidia

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/strutil"
)

// The NVIDIA frontend devices (nvidiaN, nvidiactl and nvidia-modeset) use the
// statically assigned character device major 195, see
// https://www.kernel.org/doc/html/latest/admin-guide/devices.html. The major
// registered by the driver in /proc/devices is preferred, with 195 as the
// fallback when the driver does not register a recognised name. The minor
// of each /dev/nvidiaN node is assigned by the driver per GPU and published
// in /proc/driver/nvidia/gpus/*/information. The nvidia-uvm module registers
// a dynamic character device major with two minors: nvidia-uvm and
// nvidia-uvm-tools.
const (
	frontendMajor = 195
	controlMinor  = 255
	modesetMinor  = 254
	uvmToolsMinor = 1

	// GPU minors are assigned by the driver below the reserved modeset and
	// control minors.
	maxGpuMinor = 253

	// character device majors use 12 bits
	maxMajor = 4095
)

const (
	uvmName       = "nvidia-uvm"
	tempDirPrefix = ".snapd-nvidia-"
)

// frontendNames are the names the driver may register for major 195, in
// order of preference.
var frontendNames = []string{"nvidia-frontend", "nvidia"}

const (
	charDevicesHeader  = "Character devices:"
	blockDevicesHeader = "Block devices:"
)

var (
	// syscalls, mockable for testing
	mknod = unix.Mknod
	chmod = os.Chmod
	chown = os.Chown
	lstat = os.Lstat

	// setupMutex serializes node discovery and creation; only snapd performs
	// the setup, so a package-level mutex is sufficient.
	setupMutex sync.Mutex
)

// DeviceNode describes a character device node managed by SetupDeviceNodes.
type DeviceNode struct {
	// Name is the node basename, e.g. "nvidia0".
	Name string
	// Major and Minor are the expected device numbers.
	Major uint32
	Minor uint32
}

func (n DeviceNode) String() string {
	return fmt.Sprintf("%s (%d:%d)", n.Name, n.Major, n.Minor)
}

type deviceFilePolicy struct {
	modify   bool
	uid, gid int
	mode     os.FileMode
}

// The NVIDIA driver prints unsigned decimal values, including DeviceFileMode.
// defaultFrontendPolicy applies when the driver does not publish its device
// file parameters, matching nvidia-modprobe defaults.
var defaultFrontendPolicy = deviceFilePolicy{modify: true, mode: 0666}

func readFrontendPolicy(path string) (deviceFilePolicy, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return defaultFrontendPolicy, nil
	}
	if err != nil {
		return deviceFilePolicy{}, fmt.Errorf("cannot read %s: %w", path, err)
	}
	params := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok {
			params[key] = strings.TrimSpace(value)
		}
	}
	read := func(key string, max uint64) (uint64, error) {
		value, err := strconv.ParseUint(params[key], 10, 32)
		if err != nil || value > max {
			return 0, fmt.Errorf("invalid %s %q in %s", key, params[key], path)
		}
		return value, nil
	}
	modify, err := read("ModifyDeviceFiles", 1)
	if err != nil || modify == 0 {
		return deviceFilePolicy{}, err
	}
	// chown interprets (uid_t)-1 and (gid_t)-1 as 'leave unchanged'.
	const maxID = 1<<32 - 2
	uid, err := read("DeviceFileUID", maxID)
	if err != nil {
		return deviceFilePolicy{}, err
	}
	gid, err := read("DeviceFileGID", maxID)
	if err != nil {
		return deviceFilePolicy{}, err
	}
	mode, err := read("DeviceFileMode", 0777)
	if err != nil {
		return deviceFilePolicy{}, err
	}
	return deviceFilePolicy{modify: true, uid: int(uid), gid: int(gid), mode: os.FileMode(mode)}, nil
}

// SetupDeviceNodes creates the NVIDIA character device nodes in /dev. It must
// be called after the nvidia-uvm module has been loaded, so that its dynamic
// character device major is registered in /proc/devices. GPU, control and
// modeset nodes follow the driver's device file policy. If creation is
// disabled, these nodes must already exist.
//
// The set of nodes and their device numbers is fixed and derived from /proc
// and /sys; no paths or device numbers are ever taken from arguments. An
// existing node is accepted only if it is a character device with exactly the
// expected device number; nothing pre-existing is ever replaced, removed or
// modified. The function is idempotent and safe to run concurrently.
func SetupDeviceNodes() error {
	setupMutex.Lock()
	defer setupMutex.Unlock()

	root := dirs.GlobalRootDir

	removeStaleTempDirs(filepath.Join(root, "/dev"))

	majors, err := charMajors(filepath.Join(root, "/proc/devices"))
	if err != nil {
		return err
	}
	uvmMajor, ok := majors[uvmName]
	if !ok {
		return fmt.Errorf("%s character major is not registered in %s", uvmName, filepath.Join(root, "/proc/devices"))
	}
	feMajor := uint32(frontendMajor)
	for _, name := range frontendNames {
		if major, ok := majors[name]; ok {
			feMajor = major
			break
		}
	}

	minors, err := gpuMinors(filepath.Join(root, "/proc/driver/nvidia/gpus"))
	if err != nil {
		return err
	}

	// nvidia-modeset registers its device node only when the module is loaded
	_, statErr := os.Stat(filepath.Join(root, "/sys/module/nvidia_modeset"))
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	nodes := deviceNodes(feMajor, uvmMajor, minors, statErr == nil)

	frontendPolicy, err := readFrontendPolicy(filepath.Join(root, "/proc/driver/nvidia/params"))
	if err != nil {
		return err
	}
	for _, node := range nodes {
		// Like nvidia-modprobe, use root:root 0666 for UVM independently
		// of the frontend driver's device file parameters.
		policy := deviceFilePolicy{modify: true, mode: 0666}
		if node.Major == feMajor {
			policy = frontendPolicy
		}
		if err := ensureCharDevice(filepath.Join(root, "/dev"), node, policy); err != nil {
			return err
		}
	}
	return nil
}

// deviceNodes computes the fixed set of NVIDIA device nodes for the given
// frontend and nvidia-uvm majors, GPU minors and whether nvidia-modeset is loaded.
func deviceNodes(feMajor, uvmMajor uint32, gpuMinors []uint32, modeset bool) []DeviceNode {
	var nodes []DeviceNode
	for _, minor := range gpuMinors {
		nodes = append(nodes, DeviceNode{
			Name:  "nvidia" + strconv.FormatUint(uint64(minor), 10),
			Major: feMajor,
			Minor: minor,
		})
	}
	nodes = append(nodes,
		DeviceNode{Name: "nvidiactl", Major: feMajor, Minor: controlMinor},
		DeviceNode{Name: "nvidia-uvm", Major: uvmMajor},
		DeviceNode{Name: "nvidia-uvm-tools", Major: uvmMajor, Minor: uvmToolsMinor},
	)
	if modeset {
		nodes = append(nodes, DeviceNode{Name: "nvidia-modeset", Major: feMajor, Minor: modesetMinor})
	}
	return nodes
}

// charMajors returns the character device majors registered by the nvidia
// drivers, by name, read from /proc/devices.
func charMajors(procDevices string) (map[string]uint32, error) {
	f, err := os.Open(procDevices)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", procDevices, err)
	}
	defer f.Close()

	majors := make(map[string]uint32)
	scanner := bufio.NewScanner(f)
	inChar := false
	for scanner.Scan() {
		line := scanner.Text()
		if line == blockDevicesHeader {
			break
		}
		if line == charDevicesHeader {
			inChar = true
			continue
		}
		if !inChar {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || (fields[1] != uvmName && !strutil.ListContains(frontendNames, fields[1])) {
			continue
		}
		major, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil || major == 0 || major > maxMajor {
			return nil, fmt.Errorf("invalid major %q registered for %s in %s", fields[0], fields[1], procDevices)
		}
		majors[fields[1]] = uint32(major)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", procDevices, err)
	}
	return majors, nil
}

// removeStaleTempDirs removes private directories left in devDir by an
// interrupted node creation. It must be called with setupMutex held.
func removeStaleTempDirs(devDir string) {
	stale, _ := filepath.Glob(filepath.Join(devDir, tempDirPrefix+"*"))
	for _, dir := range stale {
		os.RemoveAll(dir)
	}
}

// gpuMinors returns the device minors assigned by the NVIDIA driver to each
// GPU, read from /proc/driver/nvidia/gpus/*/information.
func gpuMinors(gpusDir string) ([]uint32, error) {
	entries, err := os.ReadDir(gpusDir)
	if err != nil {
		return nil, fmt.Errorf("cannot enumerate NVIDIA GPUs: %w", err)
	}
	var minors []uint32
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		minor, err := readGpuMinor(filepath.Join(gpusDir, entry.Name(), "information"))
		if err != nil {
			return nil, err
		}
		minors = append(minors, minor)
	}
	return minors, nil
}

// readGpuMinor reads the "Device Minor" of a single GPU from its information
// file, with lines like:
//
//	Device Minor:  0
func readGpuMinor(path string) (uint32, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("cannot read %s: %w", path, err)
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "Device" || fields[1] != "Minor:" {
			continue
		}
		minor, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil || minor > maxGpuMinor {
			return 0, fmt.Errorf("invalid Device Minor %q in %s", fields[2], path)
		}
		return uint32(minor), nil
	}
	return 0, fmt.Errorf("no Device Minor in %s", path)
}

// ensureCharDevice creates the given character device node in /dev. An
// existing node is accepted only if it is a character device with exactly the
// expected device number; nothing pre-existing is ever replaced or modified.
func ensureCharDevice(devDir string, node DeviceNode, policy deviceFilePolicy) error {
	path := filepath.Join(devDir, node.Name)
	fi, err := lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if !policy.modify {
			return fmt.Errorf("cannot create missing device node %s: disabled by ModifyDeviceFiles", node)
		}
		if err := createDevice(devDir, node, policy); !errors.Is(err, os.ErrExist) {
			return err
		}
		// Another initializer published a node first.
		fi, err = lstat(path)
	}
	if err != nil {
		return fmt.Errorf("cannot create device node %s: %w", node, err)
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("cannot create device node %s: %s exists and is not a character device", node, path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot create device node %s: cannot inspect %s", node, path)
	}
	rdev := uint64(st.Rdev)
	if rdev != unix.Mkdev(node.Major, node.Minor) {
		return fmt.Errorf("cannot create device node %s: %s exists as character device %d:%d, refusing to replace it", node, path, unix.Major(rdev), unix.Minor(rdev))
	}
	// the existing node is exactly as expected, nothing to do
	return nil
}

// Set ownership and mode in private before making the node accessible. Link
// publishes it without replacing a node created concurrently by another tool.
func createDevice(devDir string, node DeviceNode, policy deviceFilePolicy) error {
	dir, err := os.MkdirTemp(devDir, tempDirPrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, node.Name)
	if err := mknod(tmp, syscall.S_IFCHR, int(unix.Mkdev(node.Major, node.Minor))); err != nil {
		return fmt.Errorf("cannot create device node %s: %w", node, err)
	}
	if err := chown(tmp, policy.uid, policy.gid); err != nil {
		return fmt.Errorf("cannot set owner of device node %s: %w", node, err)
	}
	if err := chmod(tmp, policy.mode); err != nil {
		return fmt.Errorf("cannot set mode of device node %s: %w", node, err)
	}
	return os.Link(tmp, filepath.Join(devDir, node.Name))
}
