#!/usr/bin/env python3
"""SAML SSO end to end against a real Keycloak, driven like a browser.

Python standard library only. Called by run.sh in two phases:

  flow.py realm   create the Keycloak realm and its users (before the
                  gateway starts, so the IdP metadata URL resolves)
  flow.py run     register the gateway's SP at Keycloak from the gateway's
                  own SP metadata, then run every check

Everything it needs comes from the environment (see run.sh). No secret is
ever printed. Exit status 0 only when every check passed.
"""

import base64
import html
import json
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from http.cookiejar import CookieJar, DefaultCookiePolicy

KC = os.environ["KC_URL"].rstrip("/")  # http://localhost:<port>
KC_ADMIN_PW = os.environ["KC_ADMIN_PASSWORD"]
KC_USER_PW = os.environ["KC_USER_PASSWORD"]
REALM = os.environ["KC_REALM"]
GW = os.environ.get("GW_URL", "").rstrip("/")  # http://127.0.0.1:<port>
PROVIDER = os.environ.get("SAML_PROVIDER", "keycloak")
TENANT = os.environ.get("GW_TENANT", "saml-local")
GW_LOG = os.environ.get("GW_LOG", "")
USER = "alice@example.com"

# Keycloak users: (username, email). "eve" is on a domain the provider does
# not allow; "nobody" is on an allowed domain but has no console user.
KC_USERS = [
    ("alice", USER),
    ("eve", "eve@evil.example.net"),
    ("nobody", "nobody@example.com"),
]

results = []  # (name, ok, evidence)


def check(name, ok, evidence):
    results.append((name, bool(ok), evidence))
    print(("PASS " if ok else "FAIL ") + name + " -- " + evidence, flush=True)
    return ok


# ---------------------------------------------------------------- HTTP ----


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a, **k):
        return None


class Resp:
    def __init__(self, status, headers, body, url):
        self.status, self.headers, self.body, self.url = status, headers, body, url

    def header(self, name):
        return self.headers.get(name) or ""

    def set_cookies(self):
        return self.headers.get_all("Set-Cookie") or []


class LoopbackSecurePolicy(DefaultCookiePolicy):
    """Browsers treat http://localhost and http://127.0.0.1 as secure
    contexts and send Secure cookies there (Keycloak marks its login-session
    cookies Secure even on plain http); Python's jar does not by default."""

    def return_ok_secure(self, cookie, request):
        host = urllib.parse.urlparse(request.get_full_url()).hostname
        return not cookie.secure or request.type == "https" or host in ("localhost", "127.0.0.1", "::1")


class Browser:
    """A cookie-keeping client that follows redirects itself (GET only)."""

    def __init__(self):
        self.jar = CookieJar(LoopbackSecurePolicy())
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar), NoRedirect)

    def request(self, method, url, data=None, headers=None, follow=True):
        hops = 0
        while True:
            body = None
            hdrs = dict(headers or {})
            if data is not None:
                if isinstance(data, dict):
                    body = urllib.parse.urlencode(data).encode()
                    hdrs.setdefault("Content-Type", "application/x-www-form-urlencoded")
                elif isinstance(data, (bytes, bytearray)):
                    body = bytes(data)
                else:
                    body = json.dumps(data).encode()
                    hdrs.setdefault("Content-Type", "application/json")
            req = urllib.request.Request(url, data=body, method=method, headers=hdrs)
            try:
                r = self.opener.open(req, timeout=30)
                resp = Resp(r.status, r.headers, r.read().decode("utf-8", "replace"), url)
            except urllib.error.HTTPError as e:
                resp = Resp(e.code, e.headers, e.read().decode("utf-8", "replace"), url)
            loc = resp.header("Location")
            if follow and resp.status in (301, 302, 303, 307, 308) and loc and hops < 10:
                url = urllib.parse.urljoin(url, loc)
                method, data, headers = "GET", None, None
                hops += 1
                continue
            return resp

    def get(self, url, **k):
        return self.request("GET", url, **k)

    def cookie(self, name, host):
        for c in self.jar:
            if c.name == name and c.domain.lstrip(".") in (host, host + ".local"):
                return c
        return None


def jpost(b, url, obj, headers=None):
    """POST obj as JSON from browser b."""
    return b.request("POST", url, data=json.dumps(obj).encode(),
                     headers=dict({"Content-Type": "application/json"}, **(headers or {})))


def gw_host():
    return urllib.parse.urlparse(GW).hostname


# ------------------------------------------------------------ Keycloak ----


def kc_token():
    r = Browser().request("POST", KC + "/realms/master/protocol/openid-connect/token",
                          data={"grant_type": "password", "client_id": "admin-cli",
                                "username": "admin", "password": KC_ADMIN_PW})
    if r.status != 200:
        sys.exit("keycloak admin token: HTTP %d" % r.status)
    return json.loads(r.body)["access_token"]


def kc_admin(method, path, body=None, token=None):
    r = Browser().request(method, KC + "/admin/realms" + path,
                          data=None if body is None else json.dumps(body).encode(),
                          headers={"Authorization": "Bearer " + (token or kc_token()),
                                   "Content-Type": "application/json"})
    if r.status >= 300:
        sys.exit("keycloak %s %s: HTTP %d %s" % (method, path, r.status, r.body[:300]))
    return r


def phase_realm():
    tok = kc_token()
    kc_admin("POST", "", {"realm": REALM, "enabled": True, "sslRequired": "none"}, tok)
    for username, email in KC_USERS:
        kc_admin("POST", "/%s/users" % REALM, {
            "username": username, "email": email, "emailVerified": True, "enabled": True,
            "firstName": "E2E", "lastName": username,
            "credentials": [{"type": "password", "value": KC_USER_PW, "temporary": False}],
        }, tok)
    print("realm %s created with users %s" % (REALM, ", ".join(u for u, _ in KC_USERS)))


def kc_saml_client(entity_id, acs):
    """The gateway's SP at Keycloak: unsigned AuthnRequests, signed response
    and assertion (RSA-SHA256), persistent NameID, email released as the
    "email" attribute."""
    kc_admin("POST", "/%s/clients" % REALM, {
        "clientId": entity_id, "enabled": True, "protocol": "saml",
        "redirectUris": [acs], "frontchannelLogout": False,
        "attributes": {
            "saml_assertion_consumer_url_post": acs,
            "saml.client.signature": "false",
            "saml.server.signature": "true",
            "saml.assertion.signature": "true",
            "saml.signature.algorithm": "RSA_SHA256",
            "saml_name_id_format": "persistent",
            "saml.force.name.id.format": "true",
            "saml.authnstatement": "true",
        },
        "protocolMappers": [{
            "name": "email", "protocol": "saml", "protocolMapper": "saml-user-property-mapper",
            "config": {"user.attribute": "email", "attribute.name": "email", "attribute.nameformat": "Basic"},
        }],
    })


# ------------------------------------------------------------- the flow ---

RE_KC_FORM = re.compile(r'<form[^>]+id="kc-form-login"[^>]+action="([^"]+)"')
RE_FORM = re.compile(r'(?s)<form[^>]*action="([^"]+)"')
RE_SAMLRESP = re.compile(r'name="SAMLResponse"\s+value="([^"]+)"')
RE_RELAY = re.compile(r'name="RelayState"\s+value="([^"]+)"')


class Post:
    def __init__(self, action, saml_response, relay_state, state_cookies):
        self.action, self.saml_response, self.relay_state = action, saml_response, relay_state
        self.state_cookies = state_cookies  # [(name, value)] the start set


def to_acs(b, username):
    """Start a SAML login, sign in at Keycloak, return Keycloak's auto-post
    form without submitting it."""
    start = GW + "/api/v1/auth/saml/%s/start?return_to=%%2Fconnectors" % PROVIDER
    r = b.get(start)
    m = RE_KC_FORM.search(r.body)
    if r.status != 200 or not m or urllib.parse.urlparse(r.url).hostname == gw_host():
        raise RuntimeError("start did not reach the Keycloak login page: HTTP %d at %s" % (r.status, r.url))
    state = [(c.name, c.value) for c in b.jar
             if c.name.startswith("gw_saml") and c.domain.lstrip(".") in (gw_host(), gw_host() + ".local")]
    if not state:
        raise RuntimeError("start set no gw_saml login-state cookie")
    r = b.request("POST", html.unescape(m.group(1)),
                  data={"username": username, "password": KC_USER_PW, "credentialId": ""})
    fm, sm, rm = RE_FORM.search(r.body), RE_SAMLRESP.search(r.body), RE_RELAY.search(r.body)
    if r.status != 200 or not (fm and sm and rm):
        msg = re.search(r'(?s)<(?:span|div)[^>]*(?:kc-feedback-text|instruction|kc-page-title)[^>]*>(.*?)</', r.body)
        raise RuntimeError("Keycloak login POST gave no SAML auto-post form: HTTP %d %r; cookies %s" % (
            r.status, msg.group(1).strip()[:200] if msg else r.body[:200],
            [(c.name, c.domain, c.secure) for c in b.jar]))
    return Post(html.unescape(fm.group(1)), html.unescape(sm.group(1)), html.unescape(rm.group(1)), state)


def submit(b, p, saml_response=None):
    return b.request("POST", p.action, data={"SAMLResponse": saml_response or p.saml_response,
                                             "RelayState": p.relay_state}, follow=False)


def has_session_cookie(resp):
    for sc in resp.set_cookies():
        name, _, rest = sc.partition("=")
        if name.strip() == "gw_session" and "Max-Age=0" not in rest and not rest.startswith(";"):
            return True
    return False


def me(b):
    r = b.get(GW + "/api/v1/auth/me")
    try:
        return r.status, json.loads(r.body)
    except ValueError:
        return r.status, {}


def last_refusal_log():
    """The gateway's most recent "sso login refused" log line (JSON or text
    format), as (code, error)."""
    if not GW_LOG or not os.path.exists(GW_LOG):
        return None, None
    last = None
    with open(GW_LOG, encoding="utf-8", errors="replace") as f:
        for line in f:
            if "sso login refused" in line:
                last = line
    if last is None:
        return None, None
    try:
        d = json.loads(last)
        return d.get("code"), d.get("error", "")
    except ValueError:
        code = re.search(r'\bcode=(\S+)', last)
        err = re.search(r'\berror="((?:[^"\\]|\\.)*)"|\berror=(\S+)', last)
        return (code.group(1) if code else None,
                (err.group(1) or err.group(2)) if err else "")


class Audit:
    """Reads GET /auth/audit with the platform-admin bootstrap API key."""

    def __init__(self, key):
        self.key = key

    def last(self, action):
        r = Browser().get(GW + "/api/v1/auth/audit?action=%s&limit=1" % action,
                          headers={"X-Gateway-Key": self.key})
        if r.status != 200:
            return "HTTP %d" % r.status
        items = json.loads(r.body).get("items") or []
        return items[0]["detail"] if items else ""


def expect_refused(name, b, p, code, audit, log_pattern, saml_response=None):
    before = time.time()
    r = submit(b, p, saml_response)
    loc = r.header("Location")
    ok = check(name + ": 302 to /login?sso_error=" + code,
               r.status == 302 and loc == "/login?sso_error=" + code,
               "HTTP %d Location %r" % (r.status, loc))
    check(name + ": no session cookie", not has_session_cookie(r), "Set-Cookie names: %s" %
          [c.split("=", 1)[0] for c in r.set_cookies()])
    st, _ = me(b)
    check(name + ": /auth/me is 401", st == 401, "HTTP %d" % st)
    d = audit.last("login_fail")
    check(name + ": audit login_fail", d == "saml:%s:%s" % (PROVIDER, code), "detail %r" % d)
    time.sleep(0.2)  # the log line is written before the response; let it flush
    lcode, lerr = last_refusal_log()
    check(name + ": gateway log reason", lcode == code and re.search(log_pattern, lerr or "", re.I) is not None,
          "code=%s error=%r" % (lcode, (lerr or "")[:200]))
    return ok


def tamper_email(saml_response_b64, old, new):
    """Swap the email attribute value inside the signed assertion, keeping
    the XML and the base64 well formed (so only the signature can refuse it)."""
    xml = base64.b64decode(saml_response_b64).decode("utf-8")
    if old not in xml:
        raise RuntimeError("email %r not found in the assertion" % old)
    return base64.b64encode(xml.replace(old, new).encode("utf-8")).decode("ascii")


def strip_signatures(saml_response_b64):
    xml = base64.b64decode(saml_response_b64).decode("utf-8")
    out, n = re.subn(r'(?s)<(\w+:)?Signature\b[^>]*>.*?</(\w+:)?Signature>', "", xml)
    if n == 0:
        raise RuntimeError("no Signature element in the response")
    return base64.b64encode(out.encode("utf-8")).decode("ascii"), n


def phase_run():
    temp_pw = os.environ["GW_USER_TEMP_PASSWORD"]
    new_pw = os.environ["GW_USER_NEW_PASSWORD"]
    audit = Audit(os.environ["GW_ADMIN_KEY"])
    acs_expected = GW + "/api/v1/auth/saml/%s/acs" % PROVIDER

    # 1. The login page's provider list.
    r = Browser().get(GW + "/api/v1/auth/config")
    provs = json.loads(r.body).get("sso_providers", []) if r.status == 200 else []
    ent = [p for p in provs if p.get("name") == PROVIDER]
    check("auth/config lists the SAML provider",
          ent and ent[0].get("protocol") == "saml" and ent[0].get("start_url") == "/api/v1/auth/saml/%s/start" % PROVIDER,
          "HTTP %d sso_providers=%s" % (r.status, json.dumps(provs)))

    # 2. SP metadata -> the Keycloak client.
    r = Browser().get(GW + "/api/v1/auth/saml/%s/metadata" % PROVIDER)
    entity_id, acs = None, None
    if r.status == 200:
        root = ET.fromstring(r.body)
        entity_id = root.get("entityID")
        for el in root.iter("{urn:oasis:names:tc:SAML:2.0:metadata}AssertionConsumerService"):
            if el.get("Binding") == "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST":
                acs = el.get("Location")
                break
    check("SP metadata", r.status == 200 and r.header("Content-Type") == "application/samlmetadata+xml"
          and entity_id and acs == acs_expected,
          "HTTP %d type %s entityID %s ACS %s" % (r.status, r.header("Content-Type"), entity_id, acs))
    if not (entity_id and acs):
        return
    kc_saml_client(entity_id, acs)
    print("keycloak SAML client registered: %s -> %s" % (entity_id, acs))

    # 3. Password login is unchanged (temporary password -> change -> log in).
    b = Browser()
    r = jpost(b, GW + "/api/v1/auth/login", {"tenant": TENANT, "username": USER, "password": temp_pw})
    st, m = me(b)
    check("password login (temporary password)", r.status == 200 and st == 200 and m.get("auth_method") == "session"
          and m.get("must_change_password") is True, "login HTTP %d, me HTTP %d auth_method=%s must_change=%s"
          % (r.status, st, m.get("auth_method"), m.get("must_change_password")))
    body = {"current_password": temp_pw, "new_password": new_pw}
    r = jpost(b, GW + "/api/v1/auth/password", body)
    check("password change without CSRF token is refused", r.status == 403, "HTTP %d" % r.status)
    r = jpost(b, GW + "/api/v1/auth/password", body, {"X-CSRF-Token": m.get("csrf_token", "")})
    check("password change with CSRF token", r.status in (200, 204), "HTTP %d" % r.status)
    b = Browser()
    r = jpost(b, GW + "/api/v1/auth/login", {"tenant": TENANT, "username": USER, "password": new_pw})
    st, m = me(b)
    check("password login (new password)", r.status == 200 and st == 200 and m.get("auth_method") == "session"
          and m.get("must_change_password") is False, "login HTTP %d, me HTTP %d must_change=%s"
          % (r.status, st, m.get("must_change_password")))
    r = b.request("POST", GW + "/api/v1/auth/logout", headers={"X-CSRF-Token": m.get("csrf_token", "")})
    check("logout", r.status in (200, 204) and me(b)[0] == 401, "HTTP %d" % r.status)

    # 4. SAML happy path, like a browser.
    b = Browser()
    p = to_acs(b, "alice")
    check("Keycloak posts to the gateway ACS", p.action == acs_expected, "form action %s" % p.action)
    r = submit(b, p)
    check("ACS accepts the signed response", r.status == 200 and 'content="0;url=/connectors"' in r.body
          and has_session_cookie(r), "HTTP %d, session cookie %s" % (r.status, has_session_cookie(r)))
    r2 = b.get(GW + "/connectors")
    check("follow the redirect to /connectors", r2.status == 200 and "<html" in r2.body.lower(),
          "HTTP %d" % r2.status)
    st, m = me(b)
    user = m.get("user") or {}
    check("/auth/me shows the SAML session", st == 200 and m.get("auth_method") == "saml" and m.get("kind") == "user"
          and user.get("username") == USER and m.get("csrf_token"),
          "HTTP %d auth_method=%s kind=%s username=%s csrf=%s" % (st, m.get("auth_method"), m.get("kind"),
                                                              user.get("username"), bool(m.get("csrf_token"))))
    d = audit.last("login_ok")
    check("audit login_ok", d == "saml:" + PROVIDER, "detail %r" % d)

    # 5. A state-changing request on the SAML session needs the CSRF token.
    probe = json.dumps({"username": "csrf-probe-%d@example.com" % int(time.time()), "role": "viewer",
                        "sso_only": True}).encode()
    jh = {"Content-Type": "application/json"}
    r = b.request("POST", GW + "/api/v1/users", data=probe, headers=jh)
    check("POST /users without CSRF token is refused", r.status == 403, "HTTP %d" % r.status)
    r = b.request("POST", GW + "/api/v1/users", data=probe, headers=dict(jh, **{"X-CSRF-Token": m.get("csrf_token", "")}))
    check("POST /users with CSRF token", r.status == 201, "HTTP %d" % r.status)

    # 6. Replay: the same response and RelayState with the captured
    # login-state cookie, from a fresh browser. Only one-time use can refuse.
    rb = Browser()
    cookie_hdr = "; ".join("%s=%s" % c for c in p.state_cookies)
    rr = rb.request("POST", p.action, data={"SAMLResponse": p.saml_response, "RelayState": p.relay_state},
                    headers={"Cookie": cookie_hdr}, follow=False)
    loc = rr.header("Location")
    check("replay: 302 to /login?sso_error=token", rr.status == 302 and loc == "/login?sso_error=token",
          "HTTP %d Location %r" % (rr.status, loc))
    check("replay: no session cookie", not has_session_cookie(rr), "")
    d = audit.last("login_fail")
    check("replay: audit login_fail", d == "saml:%s:token" % PROVIDER, "detail %r" % d)
    time.sleep(0.2)
    lcode, lerr = last_refusal_log()
    check("replay: gateway log reason", lcode == "token" and "already been used" in (lerr or ""),
          "code=%s error=%r" % (lcode, (lerr or "")[:200]))

    # 7. Disallowed domain, unknown user.
    b = Browser()
    expect_refused("disallowed domain (eve@evil.example.net)", b, to_acs(b, "eve"), "domain", audit, r"domain|allowed")
    b = Browser()
    expect_refused("unknown user, provision existing (nobody@example.com)", b, to_acs(b, "nobody"), "no_user", audit,
                   r"user")

    # 8. Tampered responses (fresh, never-submitted logins).
    b = Browser()
    p = to_acs(b, "nobody")
    expect_refused("tampered assertion (email swapped to %s)" % USER, b, p, "token", audit, r"signature|digest",
                   saml_response=tamper_email(p.saml_response, "nobody@example.com", USER))
    b = Browser()
    p = to_acs(b, "alice")
    stripped, n = strip_signatures(p.saml_response)
    expect_refused("signatures stripped (%d removed)" % n, b, p, "token", audit, r"signature", saml_response=stripped)


def main():
    phase = sys.argv[1] if len(sys.argv) > 1 else ""
    if phase == "realm":
        phase_realm()
        return 0
    if phase != "run":
        sys.exit("usage: flow.py realm|run")
    try:
        phase_run()
    except Exception as e:  # an aborted flow is a failure, with its reason
        check("flow aborted", False, "%s: %s" % (type(e).__name__, e))
    failed = [n for n, ok, _ in results if not ok]
    print("\n%d checks, %d failed" % (len(results), len(failed)))
    for n in failed:
        print("  FAILED: " + n)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
