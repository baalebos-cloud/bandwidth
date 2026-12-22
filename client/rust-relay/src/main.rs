//! Reference node for the bandwidth platform.
//!
//! It keeps one tunnel open to the gateway and connects to the sites
//! customers ask for, subject to its own safety rules (egress.rs) and the
//! owner's limits. It earns from traffic customers request. Nothing it
//! sends on its own is counted.
//!
//! First run: creates an Ed25519 device key, logs the owner in by phone and
//! registers the key. Later runs only need the state file.

mod api;
mod egress;
mod tunnel;

use anyhow::{Context, Result};
use base64::{engine::general_purpose::STANDARD as B64, Engine};
use ed25519_dalek::SigningKey;
use serde::{Deserialize, Serialize};
use std::fs;
use std::io::Write;
use std::os::unix::fs::OpenOptionsExt;
use std::str::FromStr;
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio_rustls::rustls::pki_types::{pem::PemObject, CertificateDer, ServerName};
use tokio_rustls::rustls::{crypto::aws_lc_rs, ClientConfig, RootCertStore};
use tokio_rustls::TlsConnector;

fn env(name: &str, default: &str) -> String {
    std::env::var(name).ok().filter(|v| !v.is_empty()).unwrap_or_else(|| default.into())
}

fn env_num<T: FromStr>(name: &str, default: &str) -> Result<T> {
    let v = env(name, default);
    v.parse().ok().with_context(|| format!("{name} must be a number, got {v:?}"))
}

/// The node's identity. Whoever holds this file can act as this node, so
/// it is only readable by the owner. The mobile apps keep the key in the
/// platform keystore instead.
#[derive(Serialize, Deserialize)]
struct State {
    node_id: String,
    device_key: String,
}

fn random_key() -> Result<SigningKey> {
    let mut seed = [0u8; 32];
    getrandom::fill(&mut seed).map_err(|e| anyhow::anyhow!("no system randomness: {e}"))?;
    Ok(SigningKey::from_bytes(&seed))
}

fn load_or_register(path: &str) -> Result<(String, SigningKey)> {
    match fs::read(path) {
        Ok(raw) => {
            let state: State = serde_json::from_slice(&raw).with_context(|| format!("reading {path}"))?;
            let seed: [u8; 32] = B64
                .decode(&state.device_key)?
                .try_into()
                .map_err(|_| anyhow::anyhow!("{path}: device_key is not 32 bytes"))?;
            return Ok((state.node_id, SigningKey::from_bytes(&seed)));
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e).with_context(|| format!("reading {path}")),
    }
    let key = random_key()?;
    let public_key = B64.encode(key.verifying_key().as_bytes());
    let node_id = api::register_node(
        &env("CONTROL_PLANE_URL", "http://127.0.0.1:8080"),
        &env("NODE_PHONE_NUMBER", "+2348000000001"),
        &public_key,
        &format!("rust-relay-{public_key}"),
    )?;
    let state = State { node_id: node_id.clone(), device_key: B64.encode(key.to_bytes()) };
    fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(path)
        .and_then(|mut f| f.write_all(&serde_json::to_vec_pretty(&state)?))
        .with_context(|| format!("writing {path}"))?;
    println!("registered node {node_id}");
    Ok((node_id, key))
}

fn tls_connector(ca_file: &str) -> Result<TlsConnector> {
    let mut roots = RootCertStore::empty();
    for cert in CertificateDer::pem_file_iter(ca_file).with_context(|| format!("reading {ca_file}"))? {
        roots.add(cert?)?;
    }
    // TLS 1.3 only: rustls is built without its "tls12" feature.
    let config = ClientConfig::builder_with_provider(Arc::new(aws_lc_rs::default_provider()))
        .with_safe_default_protocol_versions()?
        .with_root_certificates(roots)
        .with_no_client_auth();
    Ok(TlsConnector::from(Arc::new(config)))
}

fn main() -> Result<()> {
    let (node_id, key) = load_or_register(&env("NODE_STATE_FILE", "node-state.json"))?;
    let allowed_ports = env("NODE_ALLOWED_PORTS", "80,443")
        .split(',')
        .map(|p| p.trim().parse())
        .collect::<Result<_, _>>()
        .context("NODE_ALLOWED_PORTS must be a comma-separated list of ports")?;
    let cfg = tunnel::Config {
        node_id,
        key,
        gateway_addr: env("GATEWAY_ADDR", "127.0.0.1:9443"),
        server_name: ServerName::try_from(env("GATEWAY_SERVER_NAME", "localhost"))?,
        tls: tls_connector(&env("GATEWAY_CA_FILE", "gateway-cert.pem"))?,
        limits: Arc::new(tunnel::Limits::new(
            allowed_ports,
            env_num("NODE_MAX_STREAMS", "64")?,
            Duration::from_secs(env_num("NODE_IDLE_SECONDS", "90")?),
            env_num("NODE_MAX_BYTES_PER_DAY", "0")?,
        )),
    };
    tokio::runtime::Builder::new_multi_thread().enable_all().build()?.block_on(keep_connected(&cfg))
}

/// Reconnects with exponential backoff and jitter, so a gateway restart is
/// not followed by every node returning in the same instant.
async fn keep_connected(cfg: &tunnel::Config) -> Result<()> {
    let mut backoff = Duration::from_secs(1);
    loop {
        let started = Instant::now();
        let ended = tunnel::run(cfg, || println!("tunnel ready, node {}", cfg.node_id)).await;
        match ended {
            Err(e) if e.is::<tunnel::Refused>() => return Err(e),
            Err(e) => eprintln!("tunnel ended: {e:#}"),
            Ok(()) => eprintln!("tunnel closed by the gateway"),
        }
        if started.elapsed() > Duration::from_secs(60) {
            backoff = Duration::from_secs(1);
        }
        let mut r = [0u8; 1];
        let _ = getrandom::fill(&mut r);
        tokio::time::sleep(backoff.mul_f64(0.5 + f64::from(r[0]) / 255.0)).await;
        backoff = (backoff * 2).min(Duration::from_secs(60));
    }
}
