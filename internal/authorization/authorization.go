// Package authorization decides whether an authenticated subject may view
// or play a media item.
//
// Policy (deny by default):
//   - The subject must map to a known, enabled user.
//   - The user must own the media item or hold an active (unexpired) grant.
//   - Playback additionally requires the media to be in the "ready" state.
//
// Authenticated identity alone never implies access.
package authorization

import (
	"context"
	"errors"
	"fmt"
	"time"

	"media-api/internal/repository"
)

// Action is an operation on a media item.
type Action string

// Supported actions.
const (
	ActionView Action = "view"
	ActionPlay Action = "play"
)

// Access describes why access was granted.
type Access string

// Access kinds.
const (
	AccessNone   Access = ""
	AccessOwner  Access = "owner"
	AccessShared Access = "shared"
)

// Reason explains a denial (for logs and audit; never returned to clients).
type Reason string

// Denial reasons.
const (
	ReasonAllowed      Reason = "allowed"
	ReasonUnknownUser  Reason = "unknown_user"
	ReasonDisabledUser Reason = "disabled_user"
	ReasonNoGrant      Reason = "no_grant"
	ReasonGrantExpired Reason = "grant_expired"
	ReasonNotPlayable  Reason = "not_playable"
)

// Decision is the result of an authorization check.
type Decision struct {
	Allowed bool
	Access  Access
	Reason  Reason
}

// Authorizer evaluates access to media.
type Authorizer interface {
	Authorize(ctx context.Context, subject string, m repository.Media, action Action) (Decision, error)
}

// Service is the default Authorizer backed by repositories.
type Service struct {
	users  repository.UserRepository
	access repository.AccessRepository
	now    func() time.Time
}

// NewService builds an authorization Service.
func NewService(users repository.UserRepository, access repository.AccessRepository, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{users: users, access: access, now: now}
}

// Authorize implements Authorizer. Repository failures return an error and
// must be treated as a denial by callers (fail closed).
func (s *Service) Authorize(ctx context.Context, subject string, m repository.Media, action Action) (Decision, error) {
	if action != ActionView && action != ActionPlay {
		return Decision{}, fmt.Errorf("authorization: unknown action %q", action)
	}
	user, err := s.users.GetUser(ctx, subject)
	switch {
	case errors.Is(err, repository.ErrNotFound):
		return Decision{Reason: ReasonUnknownUser}, nil
	case err != nil:
		return Decision{}, fmt.Errorf("authorization: load user: %w", err)
	case user.Disabled:
		return Decision{Reason: ReasonDisabledUser}, nil
	}

	access := AccessNone
	if m.OwnerID == user.ID {
		access = AccessOwner
	} else {
		g, err := s.access.GetGrant(ctx, user.ID, m.ID)
		switch {
		case errors.Is(err, repository.ErrNotFound):
			return Decision{Reason: ReasonNoGrant}, nil
		case err != nil:
			return Decision{}, fmt.Errorf("authorization: load grant: %w", err)
		case !g.Active(s.now()):
			return Decision{Reason: ReasonGrantExpired}, nil
		}
		access = AccessShared
	}

	if m.Status == repository.MediaStatusDisabled {
		return Decision{Reason: ReasonNotPlayable}, nil
	}
	if action == ActionPlay && m.Status != repository.MediaStatusReady {
		// The caller may view the item, so it is safe to reveal that it is
		// not playable yet.
		return Decision{Access: access, Reason: ReasonNotPlayable}, nil
	}
	return Decision{Allowed: true, Access: access, Reason: ReasonAllowed}, nil
}
