// Package authorization decides whether an authenticated subject may view
// or play a media item.
//
// Policy (deny by default):
//   - The subject must map to a known, enabled user.
//   - The user must own the media item or hold an active (unexpired) grant.
//   - Playback additionally requires the media to be in the "ready" state.
//   - Managing a media item (uploading its source) is reserved for its
//     owner; a grant never confers it.
//   - Creating media requires a known, enabled user.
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
	// ActionManage covers owner-only changes such as uploading the source.
	ActionManage Action = "manage"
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
	ReasonNotOwner     Reason = "not_owner"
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

// AuthorizeCreate decides whether subject may create media: it must map to
// a known, enabled user. Authenticated identity alone is not enough.
func (s *Service) AuthorizeCreate(ctx context.Context, subject string) (Decision, error) {
	_, d, err := s.activeUser(ctx, subject)
	return d, err
}

// activeUser loads the user for subject. The decision is allowed only for
// a known, enabled user; repository failures return an error (fail closed).
func (s *Service) activeUser(ctx context.Context, subject string) (repository.User, Decision, error) {
	user, err := s.users.GetUser(ctx, subject)
	switch {
	case errors.Is(err, repository.ErrNotFound):
		return repository.User{}, Decision{Reason: ReasonUnknownUser}, nil
	case err != nil:
		return repository.User{}, Decision{}, fmt.Errorf("authorization: load user: %w", err)
	case user.Disabled:
		return repository.User{}, Decision{Reason: ReasonDisabledUser}, nil
	}
	return user, Decision{Allowed: true, Reason: ReasonAllowed}, nil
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
	if action != ActionView && action != ActionPlay && action != ActionManage {
		return Decision{}, fmt.Errorf("authorization: unknown action %q", action)
	}
	user, d, err := s.activeUser(ctx, subject)
	if err != nil || !d.Allowed {
		return d, err
	}

	if action == ActionManage {
		switch {
		case m.OwnerID != user.ID:
			return Decision{Reason: ReasonNotOwner}, nil
		case m.Status == repository.MediaStatusDisabled:
			return Decision{Reason: ReasonNotPlayable}, nil
		}
		return Decision{Allowed: true, Access: AccessOwner, Reason: ReasonAllowed}, nil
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
