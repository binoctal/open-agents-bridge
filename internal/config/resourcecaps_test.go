package config

import "testing"

// delegation.resourceCaps of ~/.open-agents-bridge/config.json (ADR 0013,
// C3): enabled unless the config opts out, and the caps where 0 or absent
// means "derive from the machine".
func TestResourceCaps(t *testing.T) {
	no, yes := false, true
	cases := []struct {
		name      string
		config    *Config
		wantOn    bool
		wantCores int
		wantMem   int
	}{
		{"no config at all", nil, true, 0, 0},
		{"no delegation section", &Config{}, true, 0, 0},
		{
			"an empty resourceCaps",
			&Config{Delegation: &DelegationConfig{ResourceCaps: &ResourceCapsConfig{}}},
			true, 0, 0,
		},
		{
			"caps turned off",
			&Config{Delegation: &DelegationConfig{ResourceCaps: &ResourceCapsConfig{Enabled: &no}}},
			false, 0, 0,
		},
		{
			"caps turned off with values still set",
			&Config{Delegation: &DelegationConfig{ResourceCaps: &ResourceCapsConfig{Enabled: &no, CPUCores: 4, MemoryMB: 2048}}},
			false, 4, 2048,
		},
		{
			"caps turned on on purpose",
			&Config{Delegation: &DelegationConfig{ResourceCaps: &ResourceCapsConfig{Enabled: &yes}}},
			true, 0, 0,
		},
		{
			"both caps overridden",
			&Config{Delegation: &DelegationConfig{ResourceCaps: &ResourceCapsConfig{CPUCores: 3, MemoryMB: 3072}}},
			true, 3, 3072,
		},
		{
			"one cap overridden, the other derived",
			&Config{Delegation: &DelegationConfig{ResourceCaps: &ResourceCapsConfig{MemoryMB: 1024}}},
			true, 0, 1024,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			on, cores, mem := c.config.ResourceCaps()
			if on != c.wantOn || cores != c.wantCores || mem != c.wantMem {
				t.Fatalf("ResourceCaps() = (%v, %d, %d), want (%v, %d, %d)",
					on, cores, mem, c.wantOn, c.wantCores, c.wantMem)
			}
		})
	}
}
