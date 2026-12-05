package config

// Clone returns a deep copy of Config without JSON/YAML round-trip serialization,
// preserving all unexported fields (such as Scope.explicit) and pointer distinctions.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c
	out.Telemetry.RedactLocalOnlyBodies = cloneBoolPtr(c.Telemetry.RedactLocalOnlyBodies)
	out.Telemetry.Prometheus.Enabled = cloneBoolPtr(c.Telemetry.Prometheus.Enabled)
	if c.Telemetry.OTLP.Headers != nil {
		out.Telemetry.OTLP.Headers = make(map[string]string, len(c.Telemetry.OTLP.Headers))
		for k, v := range c.Telemetry.OTLP.Headers {
			out.Telemetry.OTLP.Headers[k] = v
		}
	}
	out.Telemetry.OTLP.SampleRatio = cloneFloat64Ptr(c.Telemetry.OTLP.SampleRatio)
	out.ControlPlane.RestEnabled = cloneBoolPtr(c.ControlPlane.RestEnabled)
	out.ControlPlane.MCPEnabled = cloneBoolPtr(c.ControlPlane.MCPEnabled)

	if c.Dashboard.AllowedUsers != nil {
		out.Dashboard.AllowedUsers = append([]string(nil), c.Dashboard.AllowedUsers...)
	}
	if c.Dashboard.AllowedOrgs != nil {
		out.Dashboard.AllowedOrgs = append([]string(nil), c.Dashboard.AllowedOrgs...)
	}

	out.CircuitBreakers.Default.QueueDepthOpen = cloneIntPtr(c.CircuitBreakers.Default.QueueDepthOpen)
	out.CircuitBreakers.Default.QueueDepthClose = cloneIntPtr(c.CircuitBreakers.Default.QueueDepthClose)
	if c.CircuitBreakers.Pools != nil {
		out.CircuitBreakers.Pools = make(map[string]CircuitBreakerPolicy, len(c.CircuitBreakers.Pools))
		for k, v := range c.CircuitBreakers.Pools {
			v.QueueDepthOpen = cloneIntPtr(v.QueueDepthOpen)
			v.QueueDepthClose = cloneIntPtr(v.QueueDepthClose)
			out.CircuitBreakers.Pools[k] = v
		}
	}

	if c.Providers != nil {
		out.Providers = make(map[string]*ProviderConfig, len(c.Providers))
		for k, p := range c.Providers {
			if p == nil {
				out.Providers[k] = nil
				continue
			}
			pc := *p
			if p.Keys != nil {
				pc.Keys = append([]string(nil), p.Keys...)
			}
			if p.Endpoint.Dialects != nil {
				pc.Endpoint.Dialects = append([]string(nil), p.Endpoint.Dialects...)
			}
			if p.Endpoint.DialectAuth != nil {
				pc.Endpoint.DialectAuth = make(map[string]string, len(p.Endpoint.DialectAuth))
				for dk, dv := range p.Endpoint.DialectAuth {
					pc.Endpoint.DialectAuth[dk] = dv
				}
			}
			if p.Endpoint.DialectBaseURLs != nil {
				pc.Endpoint.DialectBaseURLs = make(map[string]string, len(p.Endpoint.DialectBaseURLs))
				for dk, dv := range p.Endpoint.DialectBaseURLs {
					pc.Endpoint.DialectBaseURLs[dk] = dv
				}
			}
			if p.Passthrough != nil {
				pc.Passthrough = append([]string(nil), p.Passthrough...)
			}
			if p.Aliases != nil {
				pc.Aliases = append([]AliasRule(nil), p.Aliases...)
			}
			pc.DefaultCapabilities = cloneCapabilities(p.DefaultCapabilities)
			if p.EmbeddedCapabilities != nil {
				v := *p.EmbeddedCapabilities
				pc.EmbeddedCapabilities = &v
			}
			if p.Models != nil {
				pc.Models = make(map[string]*ModelOverrideCfg, len(p.Models))
				for mk, mv := range p.Models {
					if mv == nil {
						pc.Models[mk] = nil
						continue
					}
					pc.Models[mk] = &ModelOverrideCfg{
						Capabilities: cloneCapabilities(mv.Capabilities),
					}
				}
			}
			out.Providers[k] = &pc
		}
	}

	if c.VirtualKeys != nil {
		out.VirtualKeys = make(map[string]*VirtualKey, len(c.VirtualKeys))
		for k, vk := range c.VirtualKeys {
			if vk == nil {
				out.VirtualKeys[k] = nil
				continue
			}
			vc := *vk
			if vk.AllowedModels != nil {
				vc.AllowedModels = append([]string(nil), vk.AllowedModels...)
			}
			out.VirtualKeys[k] = &vc
		}
	}

	if c.Routing.Rules != nil {
		out.Routing.Rules = make([]RoutingRule, len(c.Routing.Rules))
		for i, r := range c.Routing.Rules {
			rc := r
			if r.Scope.Keys != nil {
				rc.Scope.Keys = append([]string(nil), r.Scope.Keys...)
			}
			out.Routing.Rules[i] = rc
		}
	}

	if c.VirtualProviders != nil {
		out.VirtualProviders = make(map[string]*VirtualProvider, len(c.VirtualProviders))
		for vpName, vp := range c.VirtualProviders {
			if vp == nil {
				out.VirtualProviders[vpName] = nil
				continue
			}
			vpc := &VirtualProvider{}
			if vp.Dialects != nil {
				vpc.Dialects = append([]string(nil), vp.Dialects...)
			}
			if vp.Models != nil {
				vpc.Models = make(map[string]*VirtualModel, len(vp.Models))
				for mName, vm := range vp.Models {
					vpc.Models[mName] = cloneVirtualModel(vm)
				}
			}
			out.VirtualProviders[vpName] = vpc
		}
	}

	return &out
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneCapabilities(c *Capabilities) *Capabilities {
	if c == nil {
		return nil
	}
	return &Capabilities{
		Vision:            cloneBoolPtr(c.Vision),
		Tools:             cloneBoolPtr(c.Tools),
		StructuredOutputs: cloneBoolPtr(c.StructuredOutputs),
		Reasoning:         cloneBoolPtr(c.Reasoning),
		ThinkingLevels:    append([]string(nil), c.ThinkingLevels...),
		ContextWindow:     cloneIntPtr(c.ContextWindow),
		MaxInputTokens:    cloneIntPtr(c.MaxInputTokens),
		MaxOutputTokens:   cloneIntPtr(c.MaxOutputTokens),
		ThinkingForm:      c.ThinkingForm,
		SamplingParams:    cloneBoolPtr(c.SamplingParams),
		OutputLimitField:  c.OutputLimitField,
		ResponsesAPI:      cloneBoolPtr(c.ResponsesAPI),
		HostedTools:       cloneStringsPtr(c.HostedTools),
	}
}

func cloneRouteSpec(r *RouteSpec) *RouteSpec {
	if r == nil {
		return nil
	}
	rc := *r
	if r.Fallbacks != nil {
		rc.Fallbacks = append([]FallbackTarget(nil), r.Fallbacks...)
	}
	return &rc
}

func cloneVirtualModel(vm *VirtualModel) *VirtualModel {
	if vm == nil {
		return nil
	}
	vc := *vm
	if vm.Dialects != nil {
		vc.Dialects = append([]string(nil), vm.Dialects...)
	}
	vc.Capabilities = cloneCapabilities(vm.Capabilities)
	vc.Route = cloneRouteSpec(vm.Route)
	vc.Classifier = cloneRouteSpec(vm.Classifier)
	vc.CatchAll = cloneRouteSpec(vm.CatchAll)
	if vm.Classes != nil {
		vc.Classes = make([]ClassConfig, len(vm.Classes))
		for i, cls := range vm.Classes {
			cc := cls
			if cls.Signals != nil {
				cc.Signals = append([]string(nil), cls.Signals...)
			}
			if cls.Examples != nil {
				cc.Examples = append([]string(nil), cls.Examples...)
			}
			cc.Route = cloneRouteSpec(cls.Route)
			vc.Classes[i] = cc
		}
	}
	return &vc
}
