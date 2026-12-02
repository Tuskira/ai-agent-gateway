DROP TABLE IF EXISTS sso_assertion_uses;
DELETE FROM user_sessions WHERE auth_method = 'saml';
ALTER TABLE user_sessions DROP CONSTRAINT user_sessions_auth_method_check;
ALTER TABLE user_sessions ADD CONSTRAINT user_sessions_auth_method_check
    CHECK (auth_method IN ('password', 'oidc'));
