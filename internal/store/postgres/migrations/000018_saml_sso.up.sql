-- SAML single sign-on: sessions may be started by a SAML login.
ALTER TABLE user_sessions DROP CONSTRAINT user_sessions_auth_method_check;
ALTER TABLE user_sessions ADD CONSTRAINT user_sessions_auth_method_check
    CHECK (auth_method IN ('password', 'oidc', 'saml'));

-- One-time use of SAML assertions, shared by every replica: a row is the
-- proof an assertion was accepted, kept until the assertion would expire.
CREATE TABLE sso_assertion_uses (
    tenant_id     UUID        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    provider      TEXT        NOT NULL,
    assertion_key TEXT        NOT NULL,  -- hex sha256(IdP entityID || 0x00 || assertion ID)
    expires_at    TIMESTAMPTZ NOT NULL,
    used_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, provider, assertion_key)
);
CREATE INDEX sso_assertion_uses_expires ON sso_assertion_uses (tenant_id, provider, expires_at);
