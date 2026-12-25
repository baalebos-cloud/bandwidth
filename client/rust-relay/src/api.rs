//! Control-plane calls: phone login and node registration.
//!
//! This only runs the first time. Afterwards the node authenticates its
//! tunnel with its own device key, and no user token is kept.

use anyhow::{bail, Context, Result};
use serde_json::{json, Value};
use std::io::{Read, Write};
use std::net::TcpStream;
use std::time::Duration;

/// Minimal HTTP/1.0 client over plain TCP: enough for three small JSON
/// calls to a local control plane, without an HTTP client dependency.
fn post(base_url: &str, path: &str, body: &Value, bearer: Option<&str>) -> Result<Value> {
    let Some(rest) = base_url.strip_prefix("http://") else {
        bail!("CONTROL_PLANE_URL must start with http:// (this reference client has no HTTPS support for API calls)");
    };
    let host = rest.trim_end_matches('/');
    let mut stream = TcpStream::connect(host).with_context(|| format!("connecting to {host}"))?;
    stream.set_read_timeout(Some(Duration::from_secs(15)))?;
    let auth = bearer.map(|t| format!("Authorization: Bearer {t}\r\n")).unwrap_or_default();
    let body = body.to_string();
    write!(
        stream,
        "POST {path} HTTP/1.0\r\nHost: {host}\r\nContent-Type: application/json\r\n{auth}Content-Length: {}\r\n\r\n{body}",
        body.len()
    )?;
    let mut resp = String::new();
    stream.read_to_string(&mut resp)?;
    let (head, body) = resp.split_once("\r\n\r\n").context("malformed HTTP response")?;
    let status = head.split_whitespace().nth(1).unwrap_or("?");
    if !status.starts_with('2') {
        bail!("{path} answered {status}: {}", body.trim());
    }
    serde_json::from_str(body).with_context(|| format!("{path}: invalid JSON"))
}

fn field(v: &Value, name: &str) -> Result<String> {
    Ok(v[name].as_str().with_context(|| format!("response has no {name:?}"))?.to_string())
}

/// Logs in as `phone` and registers this device's public key. Returns the
/// node id. No SMS provider is wired up yet, so the login code is read from
/// the response, which only happens with APP_ENV=dev.
pub fn register_node(base_url: &str, phone: &str, public_key: &str, fingerprint: &str) -> Result<String> {
    let otp = post(base_url, "/v1/auth/request-otp", &json!({ "PhoneNumber": phone }), None)?;
    let code = field(&otp, "code_for_demo_only")
        .context("the control plane did not return a demo login code (it only does with APP_ENV=dev)")?;
    let login = post(base_url, "/v1/auth/verify-otp", &json!({ "PhoneNumber": phone, "Code": code }), None)?;
    let token = field(&login, "token")?;
    let node = post(
        base_url,
        "/v1/nodes/register",
        &json!({ "DeviceFingerprint": fingerprint, "PublicKey": public_key }),
        Some(&token),
    )?;
    field(&node, "ID")
}
