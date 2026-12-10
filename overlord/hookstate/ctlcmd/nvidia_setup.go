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

package ctlcmd

import (
	"fmt"

	"github.com/snapcore/snapd/i18n"
	"github.com/snapcore/snapd/osutil/nvidia"
	"github.com/snapcore/snapd/overlord/hookstate"
	"github.com/snapcore/snapd/overlord/ifacestate/ifacerepo"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
)

var (
	shortNvidiaSetupHelp = i18n.G("Set up NVIDIA devices")
	longNvidiaSetupHelp  = i18n.G(`
The nvidia-setup command creates the NVIDIA character device nodes on the
host, for use after the nvidia-uvm module has been loaded. The caller must
be a root oneshot service in a kernel snap with a connected
nvidia-drivers-support plug.

The command creates a fixed set of device nodes in /dev; it does not load
kernel modules and does not change the device cgroup of the caller.`)

	// nvidiaSetupDeviceNodes is mocked in tests.
	nvidiaSetupDeviceNodes = nvidia.SetupDeviceNodes
)

func init() {
	addCommand("nvidia-setup", shortNvidiaSetupHelp, longNvidiaSetupHelp, func() command {
		return &nvidiaSetupCommand{}
	})
}

type nvidiaSetupCommand struct {
	baseCommand
}

// checkNvidiaSetupConnection verifies that the exact calling application is
// covered by a connected nvidia-drivers-support plug. The peer security tag,
// rather than the context cookie, identifies the calling application.
func (c *nvidiaSetupCommand) checkNvidiaSetupConnection(ctx *hookstate.Context) error {
	if c.peer == nil {
		return &ForbiddenCommandError{Message: fmt.Sprintf("cannot set up NVIDIA devices for %s: calling security tag is unavailable", ctx.InstanceName())}
	}
	app, ok := c.peer.(naming.AppSecurityTag)
	if !ok {
		return &ForbiddenCommandError{Message: fmt.Sprintf("cannot set up NVIDIA devices for %s: calling security tag is not an application", c.peer)}
	}
	if app.InstanceName() != ctx.InstanceName().String() {
		return &ForbiddenCommandError{Message: fmt.Sprintf("cannot set up NVIDIA devices for %s: calling snap does not match snapctl context", c.peer)}
	}

	st := ctx.State()
	st.Lock()
	defer st.Unlock()

	for _, plug := range ifacerepo.Get(st).ConnectedPlugs(ctx.InstanceName()) {
		if plug.Interface != "nvidia-drivers-support" || plug.Snap.Type() != snap.TypeKernel {
			continue
		}
		if service := plug.Apps[app.AppName()]; service != nil && service.Daemon == "oneshot" {
			return nil
		}
	}
	return &ForbiddenCommandError{Message: fmt.Sprintf("cannot set up NVIDIA devices for %s: required nvidia-drivers-support connection for a kernel-snap oneshot not found", c.peer)}
}

func (c *nvidiaSetupCommand) Execute(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("invalid number of arguments: expected 0, got %d", len(args))
	}

	ctx, err := c.ensureContext()
	if err != nil {
		return err
	}
	if err := c.checkNvidiaSetupConnection(ctx); err != nil {
		return err
	}

	if err := nvidiaSetupDeviceNodes(); err != nil {
		return fmt.Errorf("cannot set up NVIDIA devices for %s: %v", c.peer, err)
	}
	return nil
}
