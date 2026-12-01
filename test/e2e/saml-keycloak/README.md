# SAML SSO against a real Keycloak

`run.sh` tests SAML single sign-on end to end, with no mocks. The gateway is the
binary built from this checkout (`make build-go-only`), running on the host. The
IdP is a real Keycloak and the store is a real Postgres, each in its own Docker
container. The browser is a Python client that keeps cookies; it uses the
standard library only.

```sh
./test/e2e/saml-keycloak/run.sh            # everything, then tear down
KEEP=1 ./test/e2e/saml-keycloak/run.sh     # leave the containers running
```

Requirements: Docker, Go, `python3`, `openssl`, `curl`, `lsof`.

Every password, the master key and the admin API key are generated for each run.
They are kept in a private temporary directory that is deleted on exit, and none
is ever printed.

## Ports

| What | Default | Override |
|---|---|---|
| Keycloak | `localhost:18180` | `KC_PORT` |
| Postgres | `127.0.0.1:18432` | `PG_PORT` |
| Gateway MCP / API / LLM | `127.0.0.1:28080 / 28081 / 28082` | `GW_MCP_PORT`, `GW_API_PORT`, `GW_LLM_PORT` |

The script stops if a port is already taken. Keycloak is addressed as
`localhost` and the gateway as `127.0.0.1`, so the two keep separate cookies, as
two sites do in a browser.

## What it sets up

1. A Keycloak realm with three users:
   - `alice` (`alice@example.com`)
   - `eve` (`eve@evil.example.net`, a domain that is not allowed)
   - `nobody` (`nobody@example.com`, who has no console user)
2. The gateway, with one SAML provider, `keycloak`:
   - `idp_metadata_url` points at the realm's descriptor.
   - It belongs to tenant `saml-local`.
   - `allowed_email_domains: [example.com]`
   - `provision: existing`
   - `trust_email_attribute: true`
3. The tenant, made with `gateway bootstrap-key`. It also creates the
   platform-admin key that reads the auth audit.
4. The console user `alice@example.com` (admin, password user), made with
   `gateway create-user`.
5. The Keycloak SAML client, made from the gateway's own SP metadata (entity ID
   and HTTP-POST ACS URL). It sends signed responses and assertions (RSA-SHA256),
   a persistent NameID, and an `email` attribute.

## Checks

- `GET /api/v1/auth/config` lists the provider (`protocol: saml`).
- The SP metadata has the right content type, entity ID and ACS URL.
- Password login still works:
  - log in with the temporary password (`must_change_password`);
  - a password change without `X-CSRF-Token` gets 403, and with it gets 204;
  - log in with the new password, then log out.
- The SAML flow works like a browser:
  - start, redirect to Keycloak, submit the login form;
  - take the auto-post form (`SAMLResponse` + `RelayState`) and POST it to the ACS;
  - the ACS answers 200 with a meta refresh to `/connectors` and a session cookie;
  - `GET /connectors` loads;
  - `/auth/me` shows `auth_method: saml` for `alice@example.com`, with a CSRF token;
  - the audit has `login_ok saml:keycloak`.
- CSRF on the SAML session: `POST /api/v1/users` without the token gets 403, and
  with it gets 201.
- Each negative check below must give the stated error code, no session cookie,
  a 401 from `/auth/me` where checked, a `login_fail` audit row, and the expected
  reason in the gateway log:

  | Negative check | Error code | Reason in the gateway log |
  |---|---|---|
  | Replay: the same response and RelayState with the captured login-state cookie | `token` | "assertion has already been used" |
  | Disallowed domain (`eve`) | `domain` | |
  | Unknown user with `provision: existing` (`nobody`) | `no_user` | |
  | Tampered: the email in a fresh signed assertion swapped to `alice@example.com` | `token` | signature not verified |
  | Every `Signature` element stripped | `token` | "signature element not present" |

The exit status is 0 only when every check passes. On failure, the script prints
the last 40 lines of the gateway log.

The Go test `test/e2e/saml_keycloak_test.go` covers the cases that need code
inside the process: two replicas sharing one database, just-in-time users, and
`link_required`.

## Browser check over https

`run.sh` drives the flow from Python over plain http, so it only ever uses the
plain `gw_saml` cookie. This manual check proves the https cookie,
`__Host-gw_saml` (Secure, HttpOnly, Path=/, SameSite=None), survives a real
browser's cross-site HTTP-POST from the IdP to the ACS.

Result on Dec 1, 2026 (commit `fabc704`, Keycloak 26.3.3, Playwright Chromium): **pass**.

### Setup

- Keycloak at `http://localhost:18180`, Postgres at `127.0.0.1:18432`, gateway
  API at `127.0.0.1:28081`. These are the same containers, realm, users and
  gateway environment as `run.sh`.
- A local TLS terminator on `https://gw.localtest.me:18463`, forwarding to the
  gateway. `gw.localtest.me` resolves to `127.0.0.1` in public DNS. Keycloak
  (`localhost`) and the gateway (`localtest.me`) are different sites, so the
  ACS POST is cross-site.
  - The terminator is a Go `httputil.ReverseProxy` with `ListenAndServeTLS`,
    a self-signed cert (`openssl req -x509 ... -addext
    "subjectAltName=DNS:gw.localtest.me"`) and this `Rewrite`:
    `r.SetURL(upstream); r.SetXForwarded(); r.Out.Host = r.In.Host`.
  - It keeps the `Host` header and sets `X-Forwarded-Proto: https`.
  - It logs each request's path and cookie names, never their values.
- Gateway settings that differ from `run.sh`:
  - the provider's `acs_url` is `https://gw.localtest.me:18463/api/v1/auth/saml/keycloak/acs`;
  - `GATEWAY_API_TRUSTED_PROXIES=127.0.0.1/32`;
  - `GATEWAY_AUTH_COOKIE_SECURE=auto`, the default.
- The Keycloak SAML client is made with `flow.kc_saml_client(entityID, ACS)`.
  The two values come from the SP metadata fetched through the terminator:
  entity ID `https://gw.localtest.me:18463/api/v1/auth/saml/keycloak/metadata`,
  with the https ACS above.
- The `alice` Keycloak user gets a known, throwaway password, so it can be typed
  into the browser. The container is deleted afterwards.

### Steps (Playwright MCP, real Chromium)

1. Open `https://gw.localtest.me:18463/login`. Chrome shows its warning about
   the self-signed cert: click Advanced, then "Proceed to gw.localtest.me".
   This is the only exception; nothing else about certs is relaxed.
2. Click **Sign in with Keycloak SAML**. The browser goes to the Keycloak
   login page on `localhost:18180`.
3. Check the browser's cookie jar for the gateway origin
   (`context.cookies()`). It holds exactly one cookie: `__Host-gw_saml`,
   host-only `gw.localtest.me`, `path=/`, `secure=true`, `httpOnly=true`,
   `sameSite=None`.
4. Log in as `alice`. Keycloak's auto-post form sends the response to the ACS.
5. The browser lands signed in on `https://gw.localtest.me:18463/` (the
   Overview dashboard, account "AL"). Take a screenshot.
6. Open `GET /api/v1/auth/me` in the same browser.

### Evidence

- Terminator log. The cross-site ACS POST carried the state cookie, and the
  next request carried only the session cookie:

  ```
  GET  /api/v1/auth/saml/keycloak/start cookies=[]
  POST /api/v1/auth/saml/keycloak/acs   cookies=["__Host-gw_saml"]
  GET  /api/v1/auth/me                  cookies=["gw_session"]
  ```

- `/auth/me` returned 200 with `auth_method: "saml"`, `kind: "user"`,
  `email: "alice@example.com"`, `roles: ["admin"]` and a CSRF token.
- After the ACS, the cookie jar held only `gw_session` (`secure=true`,
  `httpOnly=true`, `sameSite=Strict`). The state cookie had been cleared.
- The auth audit (`GET /api/v1/auth/audit?action=login_ok&limit=1`) has
  `login_ok` with detail `saml:keycloak`.
- The console logged three request errors, none from SSO:
  - `401` on `/auth/me` before login, as expected;
  - `404` on two `/api/v1/analytics/*` calls, because no ClickHouse sink is
    configured.

Not covered: Firefox and Safari, a TLS terminator in front of Keycloak, and a
cert the browser trusts without the warning page. The browser accepted the
cookie on the origin whose warning was bypassed. A trusted cert is not expected to change that, but this was not tested.
