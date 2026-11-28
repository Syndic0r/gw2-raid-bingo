package discord

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func testResolver(get func(ctx context.Context, guildID, userID string) (*discordgo.Member, error)) *resolver {
	r := &resolver{
		cache:      map[string]cachedGuild{},
		members:    map[string]cachedMember{},
		notMembers: map[string]int64{},
		getMember:  get,
	}
	r.cache["g1"] = cachedGuild{ownerID: "owner", adminRoleIDs: map[string]struct{}{}, expiresAtUnix: time.Now().Add(time.Hour).Unix()}
	return r
}

func unknownMember() error {
	return &discordgo.RESTError{
		Response: &http.Response{StatusCode: http.StatusNotFound},
		Message:  &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownMember, Message: "Unknown Member"},
	}
}

func TestResolveCachesNotAMember(t *testing.T) {
	calls := 0
	r := testResolver(func(context.Context, string, string) (*discordgo.Member, error) {
		calls++
		return nil, unknownMember()
	})
	for i := 0; i < 5; i++ {
		if _, err := r.Resolve(context.Background(), "g1", "stranger"); !errors.Is(err, ErrNotMember) {
			t.Fatalf("call %d: err = %v, want ErrNotMember", i, err)
		}
	}
	if calls != 1 {
		t.Fatalf("Discord was asked %d times, want 1 (the answer is cached)", calls)
	}
	// /setup invalidation also forgets the negative answer.
	r.invalidate("g1")
	r.cache["g1"] = cachedGuild{ownerID: "owner", adminRoleIDs: map[string]struct{}{}, expiresAtUnix: time.Now().Add(time.Hour).Unix()}
	_, _ = r.Resolve(context.Background(), "g1", "stranger")
	if calls != 2 {
		t.Fatalf("after invalidate Discord was asked %d times in total, want 2", calls)
	}
}

func TestResolveExpiredNegativeAsksAgain(t *testing.T) {
	calls := 0
	r := testResolver(func(context.Context, string, string) (*discordgo.Member, error) {
		calls++
		return &discordgo.Member{Roles: []string{"r1"}}, nil
	})
	r.notMembers["g1:joined"] = time.Now().Add(-time.Second).Unix() // stale: the user joined since
	m, err := r.Resolve(context.Background(), "g1", "joined")
	if err != nil || calls != 1 || len(m.RoleIDs) != 1 {
		t.Fatalf("Resolve = %+v, %v (calls %d); want a fresh lookup", m, err, calls)
	}
}

func TestResolveOtherErrorsAreNotCached(t *testing.T) {
	calls := 0
	r := testResolver(func(context.Context, string, string) (*discordgo.Member, error) {
		calls++
		return nil, errors.New("discord unreachable")
	})
	for i := 0; i < 3; i++ {
		if _, err := r.Resolve(context.Background(), "g1", "u"); err == nil || errors.Is(err, ErrNotMember) {
			t.Fatalf("err = %v, want the transport error", err)
		}
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 (a transient failure must not be remembered as 'not a member')", calls)
	}
}
