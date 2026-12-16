package adminaccess

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"github.com/arm2arm/open-llm-router/internal/audit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// GlobalNetworks returns the global allowlist for every administration key.
// Empty means only each key's own networks apply. It is read on every request;
// there is no cache, so removals take effect on the next request.
func GlobalNetworks(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	var networks []string
	err := pool.QueryRow(ctx, `SELECT allowed_networks FROM admin_api_policy WHERE id`).Scan(&networks)
	return networks, err
}

// AllowedGlobally reports whether ip satisfies a possibly empty global allowlist.
func AllowedGlobally(global []string, ip netip.Addr) bool {
	return len(global) == 0 || Contains(global, ip)
}

// WithinGlobal names the first network outside a non-empty global allowlist,
// so a key that could never authenticate is not issued.
func WithinGlobal(networks, global []string) error {
	if len(global) == 0 {
		return nil
	}
	if network, ok := checkSubnets(networks, global); !ok {
		return fmt.Errorf("%w. Network %s is outside the global IP allowlist for agent access. Choose a covered network or ask an administrator to extend the allowlist", ErrInput, network)
	}
	return nil
}

// OutsideGlobal lists a key's networks that the global allowlist does not cover.
func OutsideGlobal(networks, global []string) []string {
	if len(global) == 0 {
		return nil
	}
	var out []string
	for _, network := range networks {
		if !Subnets([]string{network}, global) {
			out = append(out, network)
		}
	}
	return out
}

// SetGlobalNetworks replaces the global allowlist and records the change.
func SetGlobalNetworks(ctx context.Context, pool *pgxpool.Pool, values []string, actor audit.Actor) ([]string, error) {
	networks, err := GlobalNetworksInput(values)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInput, err.Error())
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var previous []string
		if err := tx.QueryRow(ctx, `SELECT allowed_networks FROM admin_api_policy WHERE id FOR UPDATE`).Scan(&previous); err != nil {
			return err
		}
		if slices.Equal(previous, networks) {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE admin_api_policy SET allowed_networks=$1,updated=clock_timestamp() WHERE id`, networks); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{Action: "admin_key.global_networks", Actor: actor, TargetType: "admin_api_policy", Result: audit.Succeeded, Details: map[string]any{"allowed_networks": networks, "previous_networks": previous}})
	})
	if err != nil {
		return nil, err
	}
	return networks, nil
}
