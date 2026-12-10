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

package nvidia_test

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil/nvidia"
	"github.com/snapcore/snapd/testutil"
)

func TestNvidia(t *testing.T) {
	TestingT(t)
}

type nvidiaSuite struct {
	testutil.BaseTest

	root string
}

var _ = Suite(&nvidiaSuite{})

type mknodCall struct {
	path string
	mode uint32
	dev  int
}

// fakeFileInfo is an os.FileInfo with a controllable mode and rdev.
type fakeFileInfo struct {
	name string
	mode os.FileMode
	rdev uint64
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() interface{} {
	var st syscall.Stat_t
	setRdev(&st.Rdev, f.rdev)
	return &st
}

// Stat_t.Rdev is uint32 on MIPS and uint64 on other Linux architectures.
func setRdev[T uint32 | uint64](dst *T, dev uint64) {
	*dst = T(dev)
}

// a character device mode as lstat would report it
const charDevMode = os.ModeDevice | os.ModeCharDevice | 0666

func (s *nvidiaSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	s.root = c.MkDir()
}

// mockFS writes a fake /proc/devices, a fake GPU tree and, optionally, a
// loaded nvidia-modeset module, and redirects the package root at them.
func (s *nvidiaSuite) mockFS(c *C, devices string, gpus map[string]string, modeset bool) {
	c.Assert(os.MkdirAll(filepath.Join(s.root, "proc/driver/nvidia/gpus"), 0755), IsNil)
	s.writeParams(c, "ModifyDeviceFiles: 1\nDeviceFileUID: 0\nDeviceFileGID: 0\nDeviceFileMode: 438\n")
	c.Assert(os.WriteFile(filepath.Join(s.root, "proc/devices"), []byte(devices), 0644), IsNil)
	for gpu, info := range gpus {
		c.Assert(os.MkdirAll(filepath.Join(s.root, "proc/driver/nvidia/gpus", gpu), 0755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(s.root, "proc/driver/nvidia/gpus", gpu, "information"), []byte(info), 0644), IsNil)
	}
	c.Assert(os.MkdirAll(filepath.Join(s.root, "dev"), 0755), IsNil)
	if modeset {
		c.Assert(os.MkdirAll(filepath.Join(s.root, "sys/module/nvidia_modeset"), 0755), IsNil)
	}

	oldRoot := dirs.GlobalRootDir
	dirs.SetRootDir(s.root)
	s.AddCleanup(func() { dirs.SetRootDir(oldRoot) })
}

func (s *nvidiaSuite) writeParams(c *C, params string) {
	c.Assert(os.WriteFile(filepath.Join(s.root, "proc/driver/nvidia/params"), []byte(params), 0644), IsNil)
}

func gpuInfo(minor string) string {
	return fmt.Sprintf(`Model:           Fake GPU
IRQ:             42
Video BIOS:      fake
Bus Type:        PCIe
Device Minor:    %s
`, minor)
}

const devicesContent = `Character devices:
  1 mem
  4 /dev/vc/0
  4 ttyS
195 nvidia
238 nvidia-uvm
249 nvidia-uvm-tools

Block devices:
  8 sd
239 nvidia-uvm
`

type expectedNode struct {
	name string
	dev  uint64
}

// expectedNodes returns the node set the mocked filesystem should produce
// for the given GPU minors, UVM major 238 and the given modeset state.
func (s *nvidiaSuite) expectedNodes(minors []uint32, modeset bool) []expectedNode {
	var nodes []expectedNode
	for _, minor := range minors {
		nodes = append(nodes, expectedNode{
			name: fmt.Sprintf("nvidia%d", minor),
			dev:  unix.Mkdev(nvidia.FrontendMajor, minor),
		})
	}
	nodes = append(nodes,
		expectedNode{"nvidiactl", unix.Mkdev(nvidia.FrontendMajor, nvidia.ControlMinor)},
		expectedNode{"nvidia-uvm", unix.Mkdev(238, 0)},
		expectedNode{"nvidia-uvm-tools", unix.Mkdev(238, 1)},
	)
	if modeset {
		nodes = append(nodes, expectedNode{"nvidia-modeset", unix.Mkdev(nvidia.FrontendMajor, nvidia.ModesetMinor)})
	}
	return nodes
}

// Use a regular file so tests can exercise publication without CAP_MKNOD.
func fakeMknod(path string, mode uint32, dev int) error {
	return os.WriteFile(path, nil, 0600)
}

// mockCreate records mknod calls and checks the default ownership.
func (s *nvidiaSuite) mockCreate(c *C) (mknodCalls *[]mknodCall) {
	var calls []mknodCall
	s.AddCleanup(nvidia.MockMknod(func(path string, mode uint32, dev int) error {
		calls = append(calls, mknodCall{path: path, mode: mode, dev: dev})
		return fakeMknod(path, mode, dev)
	}))
	s.AddCleanup(nvidia.MockChown(func(path string, uid, gid int) error {
		c.Check(uid, Equals, 0)
		c.Check(gid, Equals, 0)
		return nil
	}))
	return &calls
}

func (s *nvidiaSuite) TestSetupDeviceNodes(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
		// minors are not guaranteed to be consecutive
		"0000:02:00.0": gpuInfo("3"),
	}, true)
	mknodCalls := s.mockCreate(c)

	c.Assert(nvidia.SetupDeviceNodes(), IsNil)

	expected := s.expectedNodes([]uint32{0, 3}, true)
	c.Assert(*mknodCalls, HasLen, len(expected))
	for i, node := range expected {
		c.Check(filepath.Base((*mknodCalls)[i].path), Equals, node.name)
		fi, err := os.Stat(filepath.Join(s.root, "dev", node.name))
		c.Assert(err, IsNil)
		c.Check(fi.Mode().Perm(), Equals, os.FileMode(0666))
		c.Check((*mknodCalls)[i].mode, Equals, uint32(syscall.S_IFCHR))
		c.Check((*mknodCalls)[i].dev, Equals, int(node.dev))
	}
}

func (s *nvidiaSuite) TestSetupDeviceNodesNoModeset(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, false)
	mknodCalls := s.mockCreate(c)

	c.Assert(nvidia.SetupDeviceNodes(), IsNil)

	expected := s.expectedNodes([]uint32{0}, false)
	c.Assert(*mknodCalls, HasLen, len(expected))
	for i, node := range expected {
		c.Check(filepath.Base((*mknodCalls)[i].path), Equals, node.name)
	}
	c.Check(filepath.Join(s.root, "dev", "nvidia-modeset"), testutil.FileAbsent)
}

func (s *nvidiaSuite) TestSetupDeviceNodesModesetStatError(c *C) {
	s.mockFS(c, devicesContent, map[string]string{"0000:01:00.0": gpuInfo("0")}, false)
	// Make stat return ENOTDIR rather than ENOENT.
	c.Assert(os.WriteFile(filepath.Join(s.root, "sys"), nil, 0644), IsNil)
	calls := s.mockCreate(c)
	c.Check(nvidia.SetupDeviceNodes(), ErrorMatches, `stat .*/sys/module/nvidia_modeset: not a directory`)
	c.Check(*calls, HasLen, 0)
}

func (s *nvidiaSuite) TestSetupDeviceNodesExistingCorrect(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, true)

	// every node already exists with the expected device number
	existing := map[string]fakeFileInfo{}
	for _, node := range s.expectedNodes([]uint32{0}, true) {
		existing[filepath.Join(s.root, "dev", node.name)] = fakeFileInfo{
			name: node.name,
			mode: charDevMode,
			rdev: node.dev,
		}
	}
	s.writeParams(c, "ModifyDeviceFiles: 0\n")
	s.AddCleanup(nvidia.MockLstat(func(name string) (os.FileInfo, error) {
		fi, ok := existing[name]
		if !ok {
			return nil, fmt.Errorf("unexpected lstat of %s", name)
		}
		return fi, nil
	}))
	chmodCalls := 0
	s.AddCleanup(nvidia.MockChmod(func(name string, mode os.FileMode) error {
		chmodCalls++
		return nil
	}))

	// existing nodes are validated, not replaced or modified
	c.Assert(nvidia.SetupDeviceNodes(), IsNil)
	c.Check(chmodCalls, Equals, 0)
}

func (s *nvidiaSuite) TestSetupDeviceNodesExistingWrong(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, false)

	// /dev/nvidia-uvm exists as a character device with a stale major
	existing := map[string]fakeFileInfo{}
	for _, node := range s.expectedNodes([]uint32{0}, false) {
		existing[filepath.Join(s.root, "dev", node.name)] = fakeFileInfo{
			name: node.name,
			mode: charDevMode,
			rdev: node.dev,
		}
	}
	existing[filepath.Join(s.root, "dev", "nvidia-uvm")] = fakeFileInfo{
		name: "nvidia-uvm",
		mode: charDevMode,
		rdev: unix.Mkdev(244, 0),
	}
	s.AddCleanup(nvidia.MockLstat(func(name string) (os.FileInfo, error) {
		return existing[name], nil
	}))

	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, `cannot create device node nvidia-uvm \(238:0\): .*/dev/nvidia-uvm exists as character device 244:0, refusing to replace it`)
}

func (s *nvidiaSuite) TestSetupDeviceNodesExistingNotCharDevice(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, false)

	// /dev/nvidia0 exists as a regular file
	s.AddCleanup(nvidia.MockLstat(func(name string) (os.FileInfo, error) {
		return fakeFileInfo{mode: 0644}, nil
	}))

	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, `cannot create device node nvidia0 \(195:0\): .*/dev/nvidia0 exists and is not a character device`)
}

func (s *nvidiaSuite) TestFrontendDevicePolicy(c *C) {
	s.mockFS(c, devicesContent, map[string]string{"0000:01:00.0": gpuInfo("0")}, true)
	s.writeParams(c, "DeviceFileMode: 432\nDeviceFileUID: 123\nDeviceFileGID: 456\nModifyDeviceFiles: 1\n")
	s.AddCleanup(nvidia.MockMknod(fakeMknod))
	owners := make(map[string][2]int)
	s.AddCleanup(nvidia.MockChown(func(path string, uid, gid int) error {
		owners[filepath.Base(path)] = [2]int{uid, gid}
		return nil
	}))
	c.Assert(nvidia.SetupDeviceNodes(), IsNil)
	for _, node := range s.expectedNodes([]uint32{0}, true) {
		fi, err := os.Stat(filepath.Join(s.root, "dev", node.name))
		c.Assert(err, IsNil)
		owner, ok := owners[node.name]
		c.Assert(ok, Equals, true)
		if unix.Major(node.dev) == nvidia.FrontendMajor {
			c.Check(owner, Equals, [2]int{123, 456})
			c.Check(fi.Mode().Perm(), Equals, os.FileMode(0660))
		} else {
			c.Check(owner, Equals, [2]int{0, 0})
			c.Check(fi.Mode().Perm(), Equals, os.FileMode(0666))
		}
	}
}

func (s *nvidiaSuite) TestFrontendDevicePolicyRefusesCreation(c *C) {
	s.mockFS(c, devicesContent, map[string]string{"0000:01:00.0": gpuInfo("0")}, true)
	calls := s.mockCreate(c)
	s.writeParams(c, "ModifyDeviceFiles: 0\n")
	c.Check(nvidia.SetupDeviceNodes(), ErrorMatches, `cannot create missing device node nvidia0 .*: disabled by ModifyDeviceFiles`)
	s.writeParams(c, "ModifyDeviceFiles: 1\nDeviceFileUID: 0\nDeviceFileGID: 0\nDeviceFileMode: invalid\n")
	c.Check(nvidia.SetupDeviceNodes(), ErrorMatches, `invalid DeviceFileMode "invalid" in .*`)
	c.Check(*calls, HasLen, 0)
}

func (s *nvidiaSuite) TestOwnershipFailureDoesNotPublishNode(c *C) {
	s.mockFS(c, devicesContent, map[string]string{"0000:01:00.0": gpuInfo("0")}, false)
	s.AddCleanup(nvidia.MockMknod(fakeMknod))
	s.AddCleanup(nvidia.MockChown(func(path string, uid, gid int) error { return syscall.EPERM }))
	c.Check(nvidia.SetupDeviceNodes(), ErrorMatches, `cannot set owner of device node nvidia0 .*: operation not permitted`)
	entries, err := os.ReadDir(filepath.Join(s.root, "dev"))
	c.Assert(err, IsNil)
	c.Check(entries, HasLen, 0)
}

func (s *nvidiaSuite) TestSetupDeviceNodesRetriesAfterInterruptedChmod(c *C) {
	s.mockFS(c, devicesContent, map[string]string{"0000:01:00.0": gpuInfo("0")}, false)
	s.mockCreate(c)
	finalPath := filepath.Join(s.root, "dev/nvidia0")
	restore := nvidia.MockChmod(func(path string, mode os.FileMode) error {
		c.Check(finalPath, testutil.FileAbsent)
		return syscall.EINTR
	})
	err := nvidia.SetupDeviceNodes()
	restore()
	c.Assert(err, ErrorMatches, `cannot set mode of device node nvidia0 .*: interrupted system call`)
	c.Assert(finalPath, testutil.FileAbsent)

	c.Assert(nvidia.SetupDeviceNodes(), IsNil)
	fi, err := os.Stat(finalPath)
	c.Assert(err, IsNil)
	c.Check(fi.Mode().Perm(), Equals, os.FileMode(0666))
}

func (s *nvidiaSuite) TestConcurrentCreatorPreserved(c *C) {
	s.mockFS(c, devicesContent, map[string]string{"0000:01:00.0": gpuInfo("0")}, false)
	s.AddCleanup(nvidia.MockMknod(fakeMknod))
	finalPath := filepath.Join(s.root, "dev/nvidia0")
	s.AddCleanup(nvidia.MockChown(func(path string, uid, gid int) error {
		// Someone else created the destination after our initial lstat.
		return os.WriteFile(finalPath, []byte("other file"), 0600)
	}))
	c.Check(nvidia.SetupDeviceNodes(), ErrorMatches, `.*nvidia0 exists and is not a character device`)
	c.Check(finalPath, testutil.FileEquals, "other file")
}

func (s *nvidiaSuite) TestSetupDeviceNodesNoUvm(c *C) {
	// nvidia-uvm only registered as a block device, plus a decoy
	// nvidia-uvm-tools character device
	devices := `Character devices:
195 nvidia
249 nvidia-uvm-tools

Block devices:
239 nvidia-uvm
`
	s.mockFS(c, devices, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, true)
	mknodCalls := s.mockCreate(c)

	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, "nvidia-uvm character major is not registered in .*/proc/devices")
	c.Check(*mknodCalls, HasLen, 0)
}

func (s *nvidiaSuite) TestSetupDeviceNodesProcfsUnreadable(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, true)

	// /proc/devices unreadable
	c.Assert(os.Remove(filepath.Join(s.root, "proc/devices")), IsNil)
	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, "cannot read .*/proc/devices: .*")

	// the GPU directory unreadable
	c.Assert(os.WriteFile(filepath.Join(s.root, "proc/devices"), []byte(devicesContent), 0644), IsNil)
	c.Assert(os.RemoveAll(filepath.Join(s.root, "proc/driver/nvidia/gpus")), IsNil)
	err = nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, "cannot enumerate NVIDIA GPUs: .*")
}

func (s *nvidiaSuite) TestSetupDeviceNodesGpuInfoMalformed(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": "Model: Fake GPU\nIRQ: 42\n",
	}, true)

	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, "no Device Minor in .*/proc/driver/nvidia/gpus/0000:01:00.0/information")
}

func (s *nvidiaSuite) TestSetupDeviceNodesGpuMinorOutOfRange(c *C) {
	// 254 is reserved for nvidia-modeset
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("254"),
	}, true)

	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, `invalid Device Minor \"254\" in .*/proc/driver/nvidia/gpus/0000:01:00.0/information`)
}

func (s *nvidiaSuite) TestSetupDeviceNodesMknodFails(c *C) {
	s.mockFS(c, devicesContent, map[string]string{
		"0000:01:00.0": gpuInfo("0"),
	}, false)

	s.AddCleanup(nvidia.MockMknod(func(path string, mode uint32, dev int) error {
		return syscall.EACCES
	}))

	err := nvidia.SetupDeviceNodes()
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, `cannot create device node nvidia0 \(195:0\): .*`)
}
