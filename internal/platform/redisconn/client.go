// Package redisconn constructs Redis clients without exposing credentials in errors.
package redisconn

import (
	"errors"
	"net"
	"strings"

	"github.com/redis/go-redis/v9"
)

func New(address string) (*redis.Client, error) {
	if address == "" {
		return nil, nil
	}
	// Accept the existing host:port configuration during the credential rollout.
	if !strings.Contains(address, "://") {
		host, port, err := net.SplitHostPort(address)
		if err != nil || host == "" || port == "" {
			return nil, errors.New("invalid REDIS_URL; use redis:// or rediss://")
		}
		address = "redis://" + address + "/0"
	}
	options, err := redis.ParseURL(address)
	if err != nil || (options.TLSConfig == nil && !strings.HasPrefix(address, "redis://")) {
		// ParseURL errors may contain the original URL and its password.
		return nil, errors.New("invalid REDIS_URL; use redis:// or rediss://")
	}
	options.ContextTimeoutEnabled = true
	return redis.NewClient(options), nil
}
