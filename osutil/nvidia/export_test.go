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

package nvidia

import "os"

// FrontendMajor, ControlMinor and ModesetMinor are the reserved NVIDIA
// frontend device numbers, exposed for tests.
const (
	FrontendMajor = frontendMajor
	ControlMinor  = controlMinor
	ModesetMinor  = modesetMinor
)

// MockMknod overrides the mknod(2) wrapper.
func MockMknod(f func(path string, mode uint32, dev int) error) (restore func()) {
	old := mknod
	mknod = f
	return func() {
		mknod = old
	}
}

// MockChmod overrides the chmod wrapper.
func MockChmod(f func(name string, mode os.FileMode) error) (restore func()) {
	old := chmod
	chmod = f
	return func() {
		chmod = old
	}
}

// MockChown overrides the chown wrapper.
func MockChown(f func(string, int, int) error) (restore func()) {
	old := chown
	chown = f
	return func() { chown = old }
}

// MockLstat overrides the lstat wrapper.
func MockLstat(f func(name string) (os.FileInfo, error)) (restore func()) {
	old := lstat
	lstat = f
	return func() {
		lstat = old
	}
}
