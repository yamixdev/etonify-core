package option

import "github.com/sagernet/sing/common/json/badoption"

type SelectorOutboundOptions struct {
	Outbounds                 []string `json:"outbounds" reference:"outbound"`
	Default                   string   `json:"default,omitempty" reference:"outbound"`
	InterruptExistConnections bool     `json:"interrupt_exist_connections,omitempty"`
}

type URLTestOutboundOptions struct {
	Outbounds                 []string           `json:"outbounds" reference:"outbound"`
	URL                       string             `json:"url,omitempty"`
	Interval                  badoption.Duration `json:"interval,omitempty"`
	Tolerance                 uint16             `json:"tolerance,omitempty"`
	IdleTimeout               badoption.Duration `json:"idle_timeout,omitempty"`
	InterruptExistConnections bool               `json:"interrupt_exist_connections,omitempty"`
}

type ProfileOutboundOptions struct {
	Default string `json:"default" reference:"outbound"`
	Rules   []Rule `json:"rules,omitempty"`
}

type ProfileBalancerOutboundOptions struct {
	Outbounds  []string              `json:"outbounds" reference:"outbound"`
	Fallback   string                `json:"fallback,omitempty" reference:"outbound"`
	Strategy   string                `json:"strategy,omitempty"`
	URL        string                `json:"url,omitempty"`
	Interval   badoption.Duration    `json:"interval,omitempty"`
	Timeout    badoption.Duration    `json:"timeout,omitempty"`
	Sampling   int                   `json:"sampling,omitempty"`
	Expected   int                   `json:"expected,omitempty"`
	MaxRTT     badoption.Duration    `json:"max_rtt,omitempty"`
	Tolerance  float64               `json:"tolerance,omitempty"`
	Baselines  []badoption.Duration  `json:"baselines,omitempty"`
	Costs      []ProfileBalancerCost `json:"costs,omitempty"`
	SourceTags map[string]string     `json:"source_tags,omitempty"`
}

type ProfileBalancerCost struct {
	Match  string  `json:"match"`
	Regexp bool    `json:"regexp,omitempty"`
	Value  float32 `json:"value,omitempty"`
}
