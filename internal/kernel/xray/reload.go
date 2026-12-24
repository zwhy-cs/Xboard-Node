package xray

import (
	"fmt"
	"slices"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/app/proxyman/inbound"
	"github.com/xtls/xray-core/app/router"
	"github.com/xtls/xray-core/common/serial"
	xrayCore "github.com/xtls/xray-core/core"
	"google.golang.org/protobuf/proto"
)

func routingConfig(c *xrayCore.Config) *serial.TypedMessage {
	for _, app := range c.App {
		if app.Type == serial.GetMessageType(&router.Config{}) {
			return app
		}
	}
	return nil
}

func (x *Xray) reloadLive(inst *xrayCore.Instance, old, next *model.NodeSpec, users []model.UserSpec) error {
	// Rebuild the rollback config from current users, including UUID rotations
	// since the listener was first created.
	before, err := x.loadConfig(old, users)
	if err != nil {
		return x.Start(next, users)
	}
	after, err := x.loadConfig(next, users)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(before.Outbound, after.Outbound, func(a, b *xrayCore.OutboundHandlerConfig) bool {
		return proto.Equal(a, b)
	}) {
		return x.Start(next, users)
	}
	prevRules, rules := routingConfig(before), routingConfig(after)
	rulesChanged := !proto.Equal(prevRules, rules)
	r := inst.Router
	if rulesChanged {
		if r == nil || !r.Enabled() || prevRules == nil || rules == nil {
			return x.Start(next, users)
		}
		if err := withAssetDir(x.cfg.GeoDataDir, func() error {
			return r.AddRule(rules, false)
		}); err != nil {
			return fmt.Errorf("reload routes: %w", err)
		}
	}
	if proto.Equal(before.Inbound[0], after.Inbound[0]) {
		return nil
	}
	err = x.replaceInbound(inst, before.Inbound[0], after.Inbound[0], old.ServerPort != next.ServerPort)
	if err != nil && rulesChanged && x.IsRunning() {
		if rollbackErr := withAssetDir(x.cfg.GeoDataDir, func() error {
			return r.AddRule(prevRules, false)
		}); rollbackErr != nil {
			x.Stop()
			return fmt.Errorf("%w; restore routes: %v", err, rollbackErr)
		}
	}
	return err
}

func (x *Xray) replaceInbound(inst *xrayCore.Instance, prev, next *xrayCore.InboundHandlerConfig, newPort bool) error {
	if inst.Inbound == nil || inst.Dispatcher == nil {
		return fmt.Errorf("inbound manager or dispatcher unavailable")
	}

	ctx := inst.Ctx
	if newPort {
		// Probe the new listener before removing the old one so port conflicts
		// or invalid configs fail without disrupting the active listener.
		probe, err := inbound.NewHandler(ctx, next, inst.Policy, inst.Stats, inst.Dispatcher, xrayCore.NewInboundProxy)
		if err != nil {
			return err
		}
		if err := probe.Start(); err != nil {
			_ = probe.Close()
			return err
		}
		_ = probe.Close()

		if err := inst.Inbound.RemoveHandler(ctx, prev.Tag); err != nil {
			return err
		}
		if err := xrayCore.AddInboundHandler(inst, next); err != nil {
			if rollbackErr := xrayCore.AddInboundHandler(inst, prev); rollbackErr != nil {
				x.Stop()
				return fmt.Errorf("%w; restore listener: %v", err, rollbackErr)
			}
			return err
		}
		return nil
	}

	handler, err := inbound.NewHandler(ctx, next, inst.Policy, inst.Stats, inst.Dispatcher, xrayCore.NewInboundProxy)
	if err != nil {
		return err
	}
	if err := inst.Inbound.RemoveHandler(ctx, prev.Tag); err != nil {
		_ = handler.Close()
		return err
	}
	if err := inst.Inbound.AddHandler(ctx, handler); err != nil {
		if rollbackErr := xrayCore.AddInboundHandler(inst, prev); rollbackErr != nil {
			x.Stop()
			return fmt.Errorf("%w; restore listener: %v", err, rollbackErr)
		}
		return err
	}
	return nil
}
