// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/cilium/cilium/api/v1/models"
	"github.com/cilium/cilium/pkg/common"
	"github.com/cilium/cilium/pkg/maps/ctmap"
	"github.com/cilium/cilium/pkg/maps/nat"
	"github.com/cilium/cilium/pkg/maps/timestamp"
	"github.com/cilium/stream"
	"github.com/spf13/cobra"
)

var bpfCtGcCmd = cobra.Command{
	Use:   "gc global",
	Short: "Trigger safe connection tracking GC",
	Run: func(cmd *cobra.Command, args []string) {
		common.RequireRootPrivilege("cilium bpf ct gc")
		gcCt()
	},
}

var (
	clockSourceMode string
)

func init() {
	bpfCtGcCmd.Flags().StringVar(&clockSourceMode, "clocksource-mode", "", "Clock source mode of the datapath (ktime or jiffies). If unset, it is got from the agent.")
	BPFCtCmd.AddCommand(&bpfCtGcCmd)
}

func gcCt() {

	// Don't fall back to the runtime config when the agent is unavailable.
	clockSource, err := func() (*models.ClockSource, error) {
		switch clockSourceMode {
		case "":
			cs, err := timestamp.GetClockSourceFromAgent(client.Daemon)
			if err != nil {
				return nil, fmt.Errorf("unable to get clock source from agent: %w\nIf the agent is unavailable, specify it explicitly with --clocksource-mode", err)
			}
			return cs, nil
		case models.ClockSourceModeJiffies, models.ClockSourceModeKtime:
			return &models.ClockSource{Mode: clockSourceMode}, nil
		default:
			return nil, fmt.Errorf("invalid clock source mode")
		}
	}()
	if err != nil {
		Fatalf("unable to get clock source: %s", err)
	}

	ipv4, ipv6 := getIpEnableStatuses()

	// Open NAT maps separately so that a possible failure while opening the IPv4 map doesn't
	// prevent gc the IPv6 one.
	nat4, _, _ := nat.OpenGlobalMaps(log, ipv4, false)
	_, nat6, _ := nat.OpenGlobalMaps(log, false, ipv6)
	if nat4 != nil {
		if err := nat4.Open(); err != nil {
			nat4 = nil
		} else {
			defer func() { nat4.Close() }()
		}
	}
	if nat6 != nil {
		if err := nat6.Open(); err != nil {
			nat6 = nil
		} else {
			defer func() { nat6.Close() }()
		}
	}
	ctmap.InitMapInfo(nat4, nat6)

	maps := ctmap.Maps(ipv4, ipv6)

	observable4, next4, complete4 := stream.Multicast[ctmap.GCEvent]()
	observable6, next6, complete6 := stream.Multicast[ctmap.GCEvent]()
	observable4.Observe(context.Background(), ctmap.NatMapNext4, func(error) {})
	observable6.Observe(context.Background(), ctmap.NatMapNext6, func(error) {})

	var errs []error
	for _, m := range maps {
		path, err := ctmap.OpenCTMap(m)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to open %s: %w", path, err))
			continue
		}
		defer m.Close()

		filter := ctmap.GCFilter{
			RemoveExpired: true,
		}
		deleted, err := m.GCWithClockSource(filter, clockSource, next4, next6)
		if err != nil {
			errs = append(errs, fmt.Errorf("GC on %s didn't complete: %w", m.Name(), err))
		} else {
			fmt.Printf("%s: deleted %d entries\n", m.Name(), deleted)
		}
	}
	complete4(nil)
	complete6(nil)

	if err := errors.Join(errs...); err != nil {
		Fatalf("GC failed:\n%s", err)
	}

}
