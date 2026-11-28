package discord

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/Syndic0r/gw2-raid-bingo/internal/authz"
)

// resolver implements service.RoleResolver over the Discord REST API, resolving
// a member's owner flag, roles, and which roles carry the Administrator
// permission. Both the guild role list and each member's standing are cached for
// a few minutes: roles change rarely, and every web request and Discord command
// resolves permissions, so hitting Discord's API each time made every click wait
// on a REST round-trip. The cache is refreshed lazily on the first access after
// it expires (one call every few minutes per active user), and /setup clears it.
type resolver struct {
	session *discordgo.Session
	// getMember fetches one member (session.GuildMember; replaced in tests).
	getMember func(ctx context.Context, guildID, userID string) (*discordgo.Member, error)

	mu      sync.Mutex
	cache   map[string]cachedGuild
	members map[string]cachedMember
	// notMembers remembers "this user is not in that guild" for notMemberTTL. Without it every
	// /api/guilds call made one Discord REST call per bot guild for a user who is in none of
	// them, so any Discord account could burn the bot's rate limit (security audit 2026-11-27).
	notMembers map[string]int64 // key guildID:userID -> expiry (unix seconds)
}

// ErrNotMember is returned when Discord reports (or the cache remembers) that the user is not a
// member of the guild.
var ErrNotMember = errors.New("not a member of this guild")

type cachedGuild struct {
	ownerID       string
	adminRoleIDs  map[string]struct{} // roles with the Administrator permission
	expiresAtUnix int64
}

type cachedMember struct {
	member        authz.Member
	expiresAtUnix int64
}

func newResolver(s *discordgo.Session) *resolver {
	r := &resolver{
		session:    s,
		cache:      make(map[string]cachedGuild),
		members:    make(map[string]cachedMember),
		notMembers: make(map[string]int64),
	}
	r.getMember = func(ctx context.Context, guildID, userID string) (*discordgo.Member, error) {
		return s.GuildMember(guildID, userID, discordgo.WithContext(ctx))
	}
	return r
}

const (
	guildCacheTTL  = 5 * time.Minute
	memberCacheTTL = 5 * time.Minute
	notMemberTTL   = time.Minute
)

// isUnknownMember reports whether Discord answered that the user is not in the guild.
func isUnknownMember(err error) bool {
	var re *discordgo.RESTError
	if !errors.As(err, &re) {
		return false
	}
	if re.Message != nil && re.Message.Code == discordgo.ErrCodeUnknownMember {
		return true
	}
	return re.Response != nil && re.Response.StatusCode == http.StatusNotFound
}

// Resolve returns the member's authz standing in a guild, from cache when fresh.
func (r *resolver) Resolve(ctx context.Context, guildID, userID string) (authz.Member, error) {
	key := guildID + ":" + userID
	now := time.Now().Unix()

	r.mu.Lock()
	if c, ok := r.members[key]; ok && c.expiresAtUnix > now {
		r.mu.Unlock()
		return c.member, nil
	}
	if exp, ok := r.notMembers[key]; ok && exp > now {
		r.mu.Unlock()
		return authz.Member{}, ErrNotMember
	}
	r.mu.Unlock()

	g, err := r.guildInfo(guildID)
	if err != nil {
		return authz.Member{}, err
	}
	member, err := r.getMember(ctx, guildID, userID)
	if err != nil {
		if isUnknownMember(err) {
			r.mu.Lock()
			r.notMembers[key] = now + int64(notMemberTTL.Seconds())
			if len(r.notMembers) > 4096 {
				for k, exp := range r.notMembers {
					if exp <= now {
						delete(r.notMembers, k)
					}
				}
			}
			r.mu.Unlock()
			return authz.Member{}, ErrNotMember
		}
		return authz.Member{}, err
	}
	m := authz.Member{
		IsGuildOwner: userID == g.ownerID,
		RoleIDs:      member.Roles,
	}
	for _, roleID := range member.Roles {
		if _, ok := g.adminRoleIDs[roleID]; ok {
			m.AdministratorRoleIDs = append(m.AdministratorRoleIDs, roleID)
		}
	}

	r.mu.Lock()
	r.members[key] = cachedMember{member: m, expiresAtUnix: now + int64(memberCacheTTL.Seconds())}
	// The cache is filled lazily and only read entries are TTL-checked, so expired
	// entries for users who never come back would pile up forever. Sweep them once
	// the map grows past a comfortable bound (cheap: runs rarely, under the lock).
	if len(r.members) > 4096 {
		for k, v := range r.members {
			if v.expiresAtUnix <= now {
				delete(r.members, k)
			}
		}
	}
	r.mu.Unlock()
	return m, nil
}

func (r *resolver) guildInfo(guildID string) (cachedGuild, error) {
	now := time.Now().Unix()
	r.mu.Lock()
	if c, ok := r.cache[guildID]; ok && c.expiresAtUnix > now {
		r.mu.Unlock()
		return c, nil
	}
	r.mu.Unlock()

	guild, err := r.session.Guild(guildID)
	if err != nil {
		return cachedGuild{}, err
	}
	admins := make(map[string]struct{})
	for _, role := range guild.Roles {
		if role.Permissions&discordgo.PermissionAdministrator != 0 {
			admins[role.ID] = struct{}{}
		}
	}
	c := cachedGuild{ownerID: guild.OwnerID, adminRoleIDs: admins, expiresAtUnix: now + int64(guildCacheTTL.Seconds())}
	r.mu.Lock()
	r.cache[guildID] = c
	r.mu.Unlock()
	return c, nil
}

// invalidate drops a guild's cached role info and all its cached members (called
// after /setup changes), so admin-role changes take effect immediately.
func (r *resolver) invalidate(guildID string) {
	r.mu.Lock()
	delete(r.cache, guildID)
	prefix := guildID + ":"
	for key := range r.members {
		if strings.HasPrefix(key, prefix) {
			delete(r.members, key)
		}
	}
	for key := range r.notMembers {
		if strings.HasPrefix(key, prefix) {
			delete(r.notMembers, key)
		}
	}
	r.mu.Unlock()
}
