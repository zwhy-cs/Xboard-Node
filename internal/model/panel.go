package model

import (
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/panel"
)

func NodeSpecFromPanel(nc *panel.NodeConfig) *NodeSpec {
	if nc == nil {
		return nil
	}

	routes := make([]RouteRule, 0, len(nc.Routes))
	for _, route := range nc.Routes {
		routes = append(routes, RouteRule{
			ID:          route.ID,
			Match:       cloneStringSlice(route.Match),
			Action:      route.Action,
			ActionValue: route.ActionValue,
		})
	}

	outbounds := make([]OutboundConfig, 0, len(nc.CustomOutbounds))
	for _, outbound := range nc.CustomOutbounds {
		outbounds = append(outbounds, OutboundConfig{
			Tag:      outbound.Tag,
			Protocol: outbound.Protocol,
			Settings: cloneAnyMap(outbound.Settings),
			ProxyTag: outbound.ProxyTag,
		})
	}

	customRouteRules := make([]CustomRouteRule, 0, len(nc.CustomRouteRules))
	for _, rule := range nc.CustomRouteRules {
		customRouteRules = append(customRouteRules, CustomRouteRule{
			Name:     rule.Name,
			Disabled: rule.Disabled,
			Match: RouteMatch{
				Domains:        cloneStringSlice(rule.Match.Domains),
				DomainSuffixes: cloneStringSlice(rule.Match.DomainSuffixes),
				IPCIDRs:        cloneStringSlice(rule.Match.IPCIDRs),
				Ports:          cloneStringSlice(rule.Match.Ports),
				Networks:       cloneStringSlice(rule.Match.Networks),
				SourceCIDRs:    cloneStringSlice(rule.Match.SourceCIDRs),
				SourcePorts:    cloneStringSlice(rule.Match.SourcePorts),
			},
			Action: RouteAction{
				Type:   rule.Action.Type,
				Target: rule.Action.Target,
			},
		})
	}

	return &NodeSpec{
		Protocol:            nc.Protocol,
		ListenIP:            nc.ListenIP,
		ServerPort:          nc.ServerPort,
		Network:             nc.Network,
		NetworkSettings:     cloneAnyMap(nc.NetworkSettings),
		Routes:              routes,
		KernelType:          nc.KernelType,
		KernelLogLevel:      nc.KernelLogLevel,
		CustomOutbounds:     outbounds,
		CustomRoutes:        cloneMapSlice(nc.CustomRoutes),
		CustomRouteRules:    customRouteRules,
		Cipher:              nc.Cipher,
		Plugin:              nc.Plugin,
		PluginOpt:           nc.PluginOpt,
		ServerKey:           nc.ServerKey,
		TLS:                 nc.TLS,
		Flow:                nc.Flow,
		Decryption:          nc.Decryption,
		TLSSettings:         cloneAnyMap(nc.TLSSettings),
		AcceptProxyProtocol: nc.AcceptProxyProtocol,
	}
}

func NodeSpecFromPanelValidated(nc *panel.NodeConfig, kcfg config.KernelConfig) (*NodeSpec, error) {
	spec := NodeSpecFromPanel(nc)
	if err := ValidateNodeSpec(spec, kcfg); err != nil {
		return nil, err
	}
	return spec, nil
}

func UserSpecsFromPanel(users []panel.User) []UserSpec {
	if users == nil {
		return nil
	}
	out := make([]UserSpec, 0, len(users))
	for _, user := range users {
		out = append(out, UserSpec{ID: user.ID, UUID: user.UUID, SpeedLimit: user.SpeedLimit, DeviceLimit: user.DeviceLimit})
	}
	return out
}

func (n *NodeSpec) ToPanel() *panel.NodeConfig {
	if n == nil {
		return nil
	}

	routes := make([]panel.RouteRule, 0, len(n.Routes))
	for _, route := range n.Routes {
		routes = append(routes, panel.RouteRule{
			ID:          route.ID,
			Match:       cloneStringSlice(route.Match),
			Action:      route.Action,
			ActionValue: route.ActionValue,
		})
	}

	outbounds := make([]panel.OutboundConfig, 0, len(n.CustomOutbounds))
	for _, outbound := range n.CustomOutbounds {
		outbounds = append(outbounds, panel.OutboundConfig{
			Tag:      outbound.Tag,
			Protocol: outbound.Protocol,
			Settings: cloneAnyMap(outbound.Settings),
			ProxyTag: outbound.ProxyTag,
		})
	}

	customRouteRules := make([]panel.CustomRouteRule, 0, len(n.CustomRouteRules))
	for _, rule := range n.CustomRouteRules {
		customRouteRules = append(customRouteRules, panel.CustomRouteRule{
			Name:     rule.Name,
			Disabled: rule.Disabled,
			Match: panel.RouteMatch{
				Domains:        cloneStringSlice(rule.Match.Domains),
				DomainSuffixes: cloneStringSlice(rule.Match.DomainSuffixes),
				IPCIDRs:        cloneStringSlice(rule.Match.IPCIDRs),
				Ports:          cloneStringSlice(rule.Match.Ports),
				Networks:       cloneStringSlice(rule.Match.Networks),
				SourceCIDRs:    cloneStringSlice(rule.Match.SourceCIDRs),
				SourcePorts:    cloneStringSlice(rule.Match.SourcePorts),
			},
			Action: panel.RouteAction{
				Type:   rule.Action.Type,
				Target: rule.Action.Target,
			},
		})
	}

	return &panel.NodeConfig{
		Protocol:            n.Protocol,
		ListenIP:            n.ListenIP,
		ServerPort:          n.ServerPort,
		Network:             n.Network,
		NetworkSettings:     cloneAnyMap(n.NetworkSettings),
		Routes:              routes,
		KernelType:          n.KernelType,
		KernelLogLevel:      n.KernelLogLevel,
		CustomOutbounds:     outbounds,
		CustomRoutes:        cloneMapSlice(n.CustomRoutes),
		CustomRouteRules:    customRouteRules,
		Cipher:              n.Cipher,
		Plugin:              n.Plugin,
		PluginOpt:           n.PluginOpt,
		ServerKey:           n.ServerKey,
		TLS:                 n.TLS,
		Flow:                n.Flow,
		Decryption:          n.Decryption,
		TLSSettings:         cloneAnyMap(n.TLSSettings),
		AcceptProxyProtocol: n.AcceptProxyProtocol,
	}
}

func UserSpecsToPanel(users []UserSpec) []panel.User {
	if users == nil {
		return nil
	}
	out := make([]panel.User, 0, len(users))
	for _, user := range users {
		out = append(out, panel.User{ID: user.ID, UUID: user.UUID, SpeedLimit: user.SpeedLimit, DeviceLimit: user.DeviceLimit})
	}
	return out
}
