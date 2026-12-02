package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/password"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/session"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/config"
	applog "github.com/Tuskira/tusk-ai-secured-gateway/internal/log"
	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

// The single sign-on path every protocol shares once its own package
// (internal/auth/oidc, internal/auth/saml) has verified an identity:
// matching the identity to a console user, just-in-time provisioning, the
// link rules, the fixed failure codes, audit, the per-IP lockout rule and
// the session + CSRF a password login also gets.

// completeSSOLogin runs everything after a protocol verified the identity
// (OIDC callback, SAML ACS): it maps the identity to a user of tenant under
// pol, starts the same session a password login does (auth_method = the
// protocol), records and audits the login, sets the session cookie and
// answers the completion page that navigates to returnTo.
func (d Deps) completeSSOLogin(w http.ResponseWriter, r *http.Request, pol sso.Policy, tenant *store.Tenant, ident *sso.Identity, returnTo string) {
	ctx := r.Context()
	user, err := d.resolveSSOUser(r, pol, tenant.ID, ident)
	if err != nil {
		var se *sso.Error
		targetID := ""
		if user != nil {
			targetID = user.ID
		}
		if !errors.As(err, &se) {
			applog.From(ctx).Error("sso callback: resolve user failed", "protocol", pol.Protocol, "provider", pol.Provider, "error", err)
			se = &sso.Error{Code: sso.CodeProvider, Err: err}
		}
		d.ssoFail(w, r, pol.Protocol, tenant.ID, pol.Provider, ident.Email, targetID, se)
		return
	}

	lifetime := d.ssoSessionMax()
	if m := pol.SessionMax; m > 0 && m < lifetime {
		lifetime = m
	}
	_, raw, err := d.newSession(r, user, ssoSessionMethod(pol.Protocol), lifetime)
	if err != nil {
		applog.From(ctx).Error("sso callback: create session failed", "user_id", user.ID, "error", err)
		d.ssoRedirectError(w, r, sso.CodeProvider)
		return
	}
	now := time.Now()
	if err := d.Store.Users().RecordLoginSuccess(ctx, tenant.ID, user.ID, now); err != nil {
		applog.From(ctx).Error("sso callback: record success failed", "user_id", user.ID, "error", err)
	}
	if d.LoginThrottle != nil {
		d.LoginThrottle.ReportSuccess(d.clientIP(r))
	}
	d.audit(r, store.AuthAuditEntry{
		TenantID: tenant.ID, ActorKind: "user", ActorID: user.ID, Action: "login_ok", TargetUserID: user.ID,
		Detail: pol.Protocol + ":" + pol.Provider,
	})

	session.SetCookie(w, r, raw, d.Console.CookieSecure, lifetime)
	sso.WriteCompletePage(w, returnTo)
}

// ssoSessionMethod is the user_sessions.auth_method of a protocol's login.
func ssoSessionMethod(protocol string) string {
	if protocol == sso.ProtocolSAML {
		return store.SessionAuthSAML
	}
	return store.SessionAuthOIDC
}

func (d Deps) ssoSessionMax() time.Duration {
	if d.Console.SessionMax > 0 {
		return d.Console.SessionMax
	}
	return session.DefaultMax
}

// ssoRedirectError sends the browser to the console login page with a
// fixed failure code.
func (d Deps) ssoRedirectError(w http.ResponseWriter, r *http.Request, code string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, sso.LoginErrorPath(code), http.StatusFound)
}

// countsTowardLockout reports whether a failure code is charged to the
// caller's IP. The OIDC callback is a GET any web page can make a visitor's
// browser send (an <img> pointing at it), and the SAML ACS a POST any page
// can make it submit, so a failure that happens before
// the login-state cookie verifies -- no or forged state, an unknown
// provider, an error parameter or an unreachable issuer (all "state" or
// "provider") -- proves nothing about the caller and must not let a third
// party lock the visitor out of the whole API. Failures after the state
// verified (a real login through the IdP that was then refused) count.
func countsTowardLockout(code string) bool {
	return code != sso.CodeState && code != sso.CodeProvider
}

// ssoFail logs, audits and (see countsTowardLockout) counts a failed SSO
// login, then redirects with its code. The error detail goes to the
// server log only, bounded to maxSSOLogError bytes; it never carries the
// IdP's raw answer (an ID token or SAML response).
func (d Deps) ssoFail(w http.ResponseWriter, r *http.Request, protocol, tenantID, provider, email, targetUserID string, e *sso.Error) {
	var detail string
	if e.Err != nil {
		detail = truncate(e.Err.Error(), maxSSOLogError)
	}
	applog.From(r.Context()).Warn("sso login refused", "protocol", protocol, "provider", provider, "code", e.Code, "error", detail)
	if d.LoginThrottle != nil && countsTowardLockout(e.Code) {
		d.LoginThrottle.ReportFailure(d.clientIP(r))
	}
	d.audit(r, store.AuthAuditEntry{
		TenantID: tenantID, ActorKind: "anonymous", ActorID: truncate(email, 80),
		Action: "login_fail", TargetUserID: targetUserID, Detail: truncate(protocol+":"+provider+":"+e.Code, 120),
	})
	d.ssoRedirectError(w, r, e.Code)
}

// maxSSOLogError bounds the error text a refused SSO login logs.
const maxSSOLogError = 512

// ssoTenant resolves a provider's configured tenant, by id when it is a
// UUID and by slug otherwise.
func (d Deps) ssoTenant(ctx context.Context, ref string) (*store.Tenant, error) {
	if _, err := uuid.Parse(ref); err == nil {
		return d.Store.Tenants().GetByID(ctx, ref)
	}
	return d.Store.Tenants().GetBySlug(ctx, ref)
}

func refuse(code, msg string) *sso.Error {
	return &sso.Error{Code: code, Err: errors.New(msg)}
}

// resolveSSOUser maps a verified identity to a console user of tenantID,
// under the provider's policy pol (any protocol).
//
//  1. A link for (provider, issuer, subject) names the user. A link whose
//     user no longer exists (deleted) is removed and step 2 runs.
//  2. Otherwise the live user whose username is the email (lowercase) is
//     the candidate. None: refused (no_user), or created when the provider
//     provisions just in time. A candidate already linked to another
//     subject at this provider and issuer is refused (linked): a second
//     account at the issuer claiming the same address must not take the
//     user over. When the policy does not require a verified email, the
//     address may have been typed by the user at the IdP, so it links only
//     to a user with no usable password (created SSO-only or just in
//     time); a user with a password is refused (link_required).
//  3. A disabled user is refused (disabled); a platform-admin is refused
//     (role) unless the provider allows it.
//  4. A first login creates the link; later ones record the login on it.
//
// An *sso.Error is a refusal; any other error is a store failure. The
// returned user is set on a refusal when one was found (for the audit).
func (d Deps) resolveSSOUser(r *http.Request, pol sso.Policy, tenantID string, ident *sso.Identity) (*store.User, error) {
	ctx := r.Context()
	ids := d.Store.UserIdentities()
	users := d.Store.Users()

	var user *store.User
	link, err := ids.GetBySubject(ctx, tenantID, pol.Provider, ident.Issuer, ident.Subject)
	switch {
	case err == nil:
		u, err := users.Get(ctx, tenantID, link.UserID)
		switch {
		case err == nil:
			user = u
		case errors.Is(err, store.ErrNotFound):
			if err := ids.Delete(ctx, tenantID, link.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			link = nil
		default:
			return nil, err
		}
	case errors.Is(err, store.ErrNotFound):
		link = nil
	default:
		return nil, err
	}

	if user == nil {
		u, err := users.GetByUsername(ctx, tenantID, ident.Email)
		switch {
		case err == nil:
			user = u
		case errors.Is(err, store.ErrNotFound):
			if pol.Provision != config.OIDCProvisionJIT {
				return nil, refuse(sso.CodeNoUser, "no user with this email in the tenant")
			}
			if user, err = d.provisionSSOUser(r, pol, tenantID, ident); err != nil {
				return nil, err
			}
		default:
			return nil, err
		}
		other, err := ids.GetByUser(ctx, tenantID, pol.Provider, ident.Issuer, user.ID)
		switch {
		case err == nil && other.Subject != ident.Subject:
			return user, refuse(sso.CodeLinked, "the user is linked to another subject at this issuer")
		case err == nil:
			link = other
		case !errors.Is(err, store.ErrNotFound):
			return nil, err
		}
		if link == nil && !pol.VerifiedEmailRequired && !password.IsUnusable(user.PasswordHash) {
			return user, refuse(sso.CodeLinkRequired,
				"unverified email may not link to a user with a usable password; create the user SSO-only")
		}
	}

	if user.Disabled {
		return user, refuse(sso.CodeDisabled, "the user is disabled")
	}
	if user.Role == store.UserRolePlatformAdmin && !pol.AllowPlatformAdmin {
		return user, refuse(sso.CodeRole, "platform-admin users may not sign in through this provider")
	}

	now := time.Now()
	if link == nil {
		nl := &store.UserIdentity{
			TenantID: tenantID, Provider: pol.Provider, Issuer: ident.Issuer, Subject: ident.Subject,
			UserID: user.ID, Email: ident.Email,
		}
		err := ids.Create(ctx, nl)
		if errors.Is(err, store.ErrConflict) {
			// A concurrent first login may have linked it already: fine if
			// it linked this subject to this user, refused otherwise.
			got, gerr := ids.GetBySubject(ctx, tenantID, pol.Provider, ident.Issuer, ident.Subject)
			if gerr != nil || got.UserID != user.ID {
				return user, refuse(sso.CodeLinked, "the subject or the user was linked concurrently")
			}
			err = nil
		}
		if err != nil {
			return nil, err
		}
		d.discardTemporaryPassword(r, pol, user)
		return user, nil
	}
	if err := ids.RecordLogin(ctx, tenantID, link.ID, ident.Email, now); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return user, nil
}

// discardTemporaryPassword runs on a user's first SSO link: if the user
// still holds an admin-issued temporary password it never replaced
// (must_change_password), that password would otherwise stay valid for
// password login indefinitely, since SSO sessions skip the forced change.
// It is replaced by password.Unusable (audited as password_reset). Best
// effort: a failure is logged and the login goes on.
func (d Deps) discardTemporaryPassword(r *http.Request, pol sso.Policy, user *store.User) {
	if !user.MustChangePassword || password.IsUnusable(user.PasswordHash) {
		return
	}
	if err := d.Store.Users().SetPassword(r.Context(), user.TenantID, user.ID, password.Unusable, false); err != nil {
		applog.From(r.Context()).Error("sso callback: discard temporary password failed", "user_id", user.ID, "error", err)
		return
	}
	user.PasswordHash, user.MustChangePassword = password.Unusable, false
	d.audit(r, store.AuthAuditEntry{
		TenantID: user.TenantID, ActorKind: "user", ActorID: user.ID, Action: "password_reset", TargetUserID: user.ID,
		Detail: pol.Protocol + ":" + pol.Provider + ": unused temporary password discarded",
	})
}

// provisionSSOUser creates the user for a just-in-time login: username = the
// email, role = jit_role (default viewer), no usable password. An email
// that is not a valid username cannot be provisioned (no_user).
func (d Deps) provisionSSOUser(r *http.Request, pol sso.Policy, tenantID string, ident *sso.Identity) (*store.User, error) {
	ctx := r.Context()
	username, err := store.ValidateUsername(ident.Email)
	if err != nil {
		return nil, refuse(sso.CodeNoUser, "the email is not a valid username")
	}
	role := pol.JITRole
	if role == "" {
		role = store.UserRoleViewer
	}
	display := strings.TrimSpace(ident.Name)
	if validateDisplayName(display) != nil {
		display = ""
	}
	u := &store.User{TenantID: tenantID, Username: username, DisplayName: display, PasswordHash: password.Unusable, Role: role}
	if err := d.Store.Users().Create(ctx, u); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Created by a concurrent login.
			return d.Store.Users().GetByUsername(ctx, tenantID, username)
		}
		return nil, err
	}
	d.audit(r, store.AuthAuditEntry{
		TenantID: tenantID, ActorKind: "anonymous", ActorID: truncate(ident.Email, 80), Action: "user_create",
		TargetUserID: u.ID, Detail: "role=" + u.Role + " " + pol.Protocol + ":" + pol.Provider,
	})
	return u, nil
}
