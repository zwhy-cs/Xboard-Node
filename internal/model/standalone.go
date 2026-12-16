package model

import "github.com/cedar2025/xboard-node/internal/config"

func NodeSpecFromStandalone(cfg *config.Config) *NodeSpec {
	sc := cfg.Standalone
	if sc == nil {
		return nil
	}

	routes := make([]RouteRule, 0, len(sc.Node.Routes))
	for _, route := range sc.Node.Routes {
		routes = append(routes, RouteRule{
			ID:          route.ID,
			Match:       cloneStringSlice(route.Match),
			Action:      route.Action,
			ActionValue: route.ActionValue,
		})
	}

	customRouteRules := make([]CustomRouteRule, 0, len(sc.Node.CustomRouteRules))
	for _, rule := range sc.Node.CustomRouteRules {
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
			Action: RouteAction{Type: rule.Action.Type, Target: rule.Action.Target},
		})
	}

	return &NodeSpec{
		Protocol:            sc.Node.Protocol,
		ListenIP:            sc.Node.ListenIP,
		ServerPort:          sc.Node.ServerPort,
		Network:             sc.Node.Network,
		NetworkSettings:     cloneAnyMap(sc.Node.NetworkSettings),
		Routes:              routes,
		CustomRouteRules:    customRouteRules,
		KernelType:          cfg.Kernel.Type,
		KernelLogLevel:      cfg.Kernel.LogLevel,
		Cipher:              sc.Node.Cipher,
		Plugin:              sc.Node.Plugin,
		PluginOpt:           sc.Node.PluginOpt,
		ServerKey:           sc.Node.ServerKey,
		TLS:                 sc.Node.TLS,
		Flow:                sc.Node.Flow,
		Decryption:          sc.Node.Decryption,
		TLSSettings:         cloneAnyMap(sc.Node.TLSSettings),
		AcceptProxyProtocol: sc.Node.AcceptProxyProtocol,
	}
}

func NodeSpecFromStandaloneValidated(cfg *config.Config) (*NodeSpec, error) {
	spec := NodeSpecFromStandalone(cfg)
	if err := ValidateNodeSpec(spec, cfg.Kernel); err != nil {
		return nil, err
	}
	return spec, nil
}

func UserSpecsFromStandalone(cfg *config.Config) []UserSpec {
	if cfg.Standalone == nil {
		return nil
	}
	users := make([]UserSpec, 0, len(cfg.Standalone.Users))
	for _, user := range cfg.Standalone.Users {
		users = append(users, UserSpec{ID: user.ID, UUID: user.UUID, SpeedLimit: user.SpeedLimit, DeviceLimit: user.DeviceLimit})
	}
	return users
}
