// Package iplocation resolves audit IP addresses with a local ip2region
// database. Locations are derived response data and are never persisted.
package iplocation

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/lionsoul2014/ip2region/binding/golang/service"
	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
)

const searchersPerFamily = 4

type Location struct {
	Kind        string `json:"kind"`
	Country     string `json:"country,omitempty"`
	CountryCode string `json:"countryCode,omitempty"`
	Region      string `json:"region,omitempty"`
	City        string `json:"city,omitempty"`
	ISP         string `json:"isp,omitempty"`
}

type regionSearcher interface {
	Search(ip any) (string, error)
	Close()
}

type Resolver struct {
	searchers []regionSearcher
}

// NewResolver starts an offline resolver. Empty paths disable that IP family;
// configured paths must be valid matching ip2region XDB files.
func NewResolver(v4Path, v6Path string) (*Resolver, error) {
	var v4Config, v6Config *service.Config
	if v4Path != "" {
		if err := verifyXDB(v4Path); err != nil {
			return nil, err
		}
		config, err := service.NewV4Config(service.NoCache, v4Path, searchersPerFamily)
		if err != nil {
			return nil, fmt.Errorf("initialize IPv4 geo database: %w", err)
		}
		v4Config = config
	}
	if v6Path != "" {
		if err := verifyXDB(v6Path); err != nil {
			return nil, err
		}
		config, err := service.NewV6Config(service.NoCache, v6Path, searchersPerFamily)
		if err != nil {
			return nil, fmt.Errorf("initialize IPv6 geo database: %w", err)
		}
		v6Config = config
	}

	var searchers []regionSearcher
	var err error
	defer func() {
		if err != nil {
			for _, searcher := range searchers {
				searcher.Close()
			}
		}
	}()
	if v4Config != nil {
		region, newErr := service.NewIp2Region(v4Config, nil)
		if newErr != nil {
			err = fmt.Errorf("initialize IPv4 geo resolver: %w", newErr)
			return nil, err
		}
		searchers = append(searchers, region)
	}
	if v6Config != nil {
		region, newErr := service.NewIp2Region(nil, v6Config)
		if newErr != nil {
			err = fmt.Errorf("initialize IPv6 geo resolver: %w", newErr)
			return nil, err
		}
		searchers = append(searchers, region)
	}
	return &Resolver{searchers: searchers}, nil
}

func verifyXDB(path string) error {
	if err := xdb.VerifyFromFile(path); err != nil {
		return fmt.Errorf("verify geo database %q: %w", path, err)
	}
	return nil
}

// Locate returns nil only when the event has no IP field. Invalid, unresolvable,
// and lookup failures are explicitly reported as unknown instead of fabricated.
func (r *Resolver) Locate(raw string) *Location {
	if raw == "" {
		return nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" || !addr.IsValid() {
		return &Location{Kind: "unknown"}
	}
	addr = addr.Unmap()
	if addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() {
		return &Location{Kind: "private"}
	}
	if r != nil {
		canonical := addr.String()
		for _, searcher := range r.searchers {
			data, err := searcher.Search(canonical)
			if err != nil {
				continue
			}
			if location, ok := parseRegion(data); ok {
				return &location
			}
		}
	}
	return &Location{Kind: "unknown"}
}

func parseRegion(data string) (Location, bool) {
	fields := strings.Split(data, "|")
	if len(fields) != 5 {
		return Location{}, false
	}
	value := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.EqualFold(raw, "0") || strings.EqualFold(raw, "unknown") {
			return ""
		}
		return raw
	}
	location := Location{
		Kind:        "location",
		Country:     value(fields[0]),
		Region:      value(fields[1]),
		City:        value(fields[2]),
		ISP:         value(fields[3]),
		CountryCode: value(fields[4]),
	}
	if location.Country == "" && location.Region == "" && location.City == "" &&
		location.ISP == "" && location.CountryCode == "" {
		return Location{}, false
	}
	return location, true
}

func (r *Resolver) Close() {
	if r == nil {
		return
	}
	for _, searcher := range r.searchers {
		searcher.Close()
	}
	r.searchers = nil
}
