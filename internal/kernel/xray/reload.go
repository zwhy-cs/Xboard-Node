package xray

import (
	"context"
	"fmt"
	"slices"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/app/router"
	"github.com/xtls/xray-core/common/serial"
	xrayCore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/features/routing"
	"github.com/xtls/xray-core/proxy"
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
	r, _ := inst.GetFeature(routing.RouterType()).(routing.Router)
	if rulesChanged {
		if r == nil || prevRules == nil || rules == nil {
			return x.Start(next, users)
		}
		if err := r.AddRule(rules, false); err != nil {
			return fmt.Errorf("reload routes: %w", err)
		}
	}
	if proto.Equal(before.Inbound[0], after.Inbound[0]) {
		return nil
	}
	err = x.replaceInbound(inst, before.Inbound[0], after.Inbound[0], old.ServerPort != next.ServerPort)
	if err != nil && rulesChanged && x.IsRunning() {
		if rollbackErr := r.AddRule(prevRules, false); rollbackErr != nil {
			x.Stop()
			return fmt.Errorf("%w; restore routes: %v", err, rollbackErr)
		}
	}
	return err
}

type managedInbound interface {
	inbound.Handler
	proxy.GetInbound
}

// Manager.AddHandler starts its argument. A new port can be bound before
// releasing the old one, while keeping the tag used by routing and UserManager.
type startedInbound struct{ managedInbound }

func (startedInbound) Start() error { return nil }

func (x *Xray) replaceInbound(inst *xrayCore.Instance, prev, next *xrayCore.InboundHandlerConfig, newPort bool) error {
	raw, err := xrayCore.CreateObject(inst, next)
	if err != nil {
		return err
	}
	handler, ok := raw.(managedInbound)
	if !ok {
		return fmt.Errorf("unsupported inbound handler %T", raw)
	}
	if newPort {
		if err := handler.Start(); err != nil {
			handler.Close()
			return err
		}
		handler = startedInbound{handler}
	}
	ctx := context.Background()
	manager := inst.GetFeature(inbound.ManagerType()).(inbound.Manager)
	if err := manager.RemoveHandler(ctx, prev.Tag); err != nil {
		handler.Close()
		return err
	}
	if err := manager.AddHandler(ctx, handler); err != nil {
		if rollbackErr := xrayCore.AddInboundHandler(inst, prev); rollbackErr != nil {
			x.Stop()
			return fmt.Errorf("%w; restore listener: %v", err, rollbackErr)
		}
		return err
	}
	return nil
}
