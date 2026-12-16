package gateway

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
)

type GrantOptions struct {
	Tool      string
	ReadOnly  bool
	Recursive bool
	Roots     []string
	Arguments any
	Session   string
	ExpiresAt string
}

func (p *Pool) Grant(serverID string, opts GrantOptions) (Grant, error) {
	if err := validateGrantRecursion(opts.Recursive, opts.ReadOnly, opts.Roots); err != nil {
		return Grant{}, err
	}
	reg, err := p.registry()
	if err != nil {
		return Grant{}, err
	}
	if _, ok := reg.Servers[serverID]; !ok {
		return Grant{}, fmt.Errorf("unknown backend %q", serverID)
	}
	catalog, err := p.Ops.LoadCatalog(serverID)
	if err != nil {
		return Grant{}, err
	}
	var record *opsstore.ToolRecord
	for i := range catalog {
		if catalog[i].Name == opts.Tool {
			record = &catalog[i]
			break
		}
	}
	if record == nil {
		return Grant{}, fmt.Errorf("tool %q not found in cached catalog; discover first", opts.Tool)
	}
	server := reg.Servers[serverID]
	rt, currentHash, err := server.executionConfig()
	if err != nil {
		return Grant{}, err
	}
	if currentHash != record.ConfigHash {
		return Grant{}, ErrChanged
	}
	if len(opts.Roots) == 0 {
		return Grant{}, errors.New("explicit --root is required for every grant")
	}
	roots := make([]string, 0, len(opts.Roots))
	for _, root := range opts.Roots {
		if root == "*" {
			if !opts.ReadOnly {
				return Grant{}, errors.New("wildcard roots are allowed for read-only grants only")
			}
			roots = append(roots, root)
			continue
		}
		if !filepath.IsAbs(root) {
			return Grant{}, errors.New("grant roots must be absolute")
		}
		var canonical string
		if opts.Recursive || server.usesCallRoot(rt) {
			var resolveErr error
			canonical, resolveErr = resolveExistingRoot(root)
			if opts.Recursive && resolveErr != nil {
				return Grant{}, fmt.Errorf("%w: root %q must resolve to an existing path", ErrInvalidRecursiveGrant, root)
			}
		}
		if canonical == "" {
			canonical = canonicalPath(root)
		}
		roots = append(roots, canonical)
	}
	sort.Strings(roots)
	grant := Grant{ID: "g-" + strings.TrimPrefix(randomToken(), "lease-"), Tool: record.Name, SchemaHash: record.SchemaHash, Roots: roots, ReadOnly: opts.ReadOnly, Recursive: opts.Recursive}
	if !opts.ReadOnly {
		if opts.Session == "" || opts.ExpiresAt == "" || opts.Arguments == nil {
			return Grant{}, errors.New("side-effecting grants require --session, --expires and --arguments (exact JSON)")
		}
		until, err := time.Parse(time.RFC3339, opts.ExpiresAt)
		if err != nil || !until.After(time.Now()) {
			return Grant{}, errors.New("--expires must be a future RFC3339 time")
		}
		grant.Session, grant.ExpiresAt, grant.ArgumentsHash = opts.Session, until.UTC().Format(time.RFC3339), Fingerprint(opts.Arguments)
	}
	err = p.Update(func(reg *Registry) error {
		current := reg.Servers[serverID]
		if !slices.Equal(current.CWDFromRoots, server.CWDFromRoots) {
			return ErrChanged
		}
		if current.ConfigHash != currentHash {
			current.Grants = nil
		}
		current.ConfigHash = currentHash
		if len(current.Grants) >= 512 {
			return errors.New("grant limit reached")
		}
		current.Grants = append(current.Grants, grant)
		reg.Servers[serverID] = current
		return nil
	})
	return grant, err
}

func (p *Pool) Revoke(serverID, tool string) error {
	return p.Update(func(reg *Registry) error {
		server, ok := reg.Servers[serverID]
		if !ok {
			return fmt.Errorf("unknown backend %q", serverID)
		}
		kept := server.Grants[:0]
		for _, g := range server.Grants {
			if g.Tool != tool {
				kept = append(kept, g)
			}
		}
		server.Grants = kept
		reg.Servers[serverID] = server
		return nil
	})
}

// Remove deletes the backend definition and its cached catalog, denies new
// calls immediately and defers closing live leases until in-flight calls end.
func (p *Pool) Remove(serverID string) error {
	lock := p.discoveryLock(serverID)
	lock.Lock()
	defer lock.Unlock()

	err := p.Update(func(reg *Registry) error {
		if _, ok := reg.Servers[serverID]; !ok {
			return fmt.Errorf("unknown backend %q", serverID)
		}
		delete(reg.Servers, serverID)
		return nil
	})
	if err != nil {
		return err
	}
	// Once the registry no longer contains the server, invalidate its live and
	// pending lifecycle immediately. Catalog cleanup may fail independently, but
	// that must not let a removed backend publish or retain a connection.
	p.CloseServer(serverID)
	return p.Ops.RemoveServerCatalog(serverID)
}
