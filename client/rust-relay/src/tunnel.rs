//! The tunnel to the gateway: one TLS 1.3 connection, multiplexed with
//! yamux. See gateway/relayproto/relayproto.go for the protocol.

use crate::egress::{public_addr, Denylist};
use anyhow::{bail, Context, Result};
use base64::{engine::general_purpose::STANDARD as B64, Engine};
use ed25519_dalek::{Signer, SigningKey};
use futures::future::poll_fn;
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio::sync::Semaphore;
use tokio::time::{interval, timeout};
use tokio_rustls::rustls::pki_types::ServerName;
use tokio_rustls::TlsConnector;
use tokio_util::compat::{FuturesAsyncReadCompatExt, TokioAsyncReadCompatExt};

const VERSION: u32 = 1;
const AUTH_CONTEXT: &[u8] = b"bandwidth-node-auth-v1\0";
const HEARTBEAT: Duration = Duration::from_secs(20);
const LOGIN_TIMEOUT: Duration = Duration::from_secs(15);
const DNS_TIMEOUT: Duration = Duration::from_secs(5);
const CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
const MAX_CONTROL_FRAME: usize = 1 << 20;
const MAX_DIAL_FRAME: usize = 4 << 10;

pub struct Config {
    pub node_id: String,
    pub key: SigningKey,
    pub gateway_addr: String,
    pub server_name: ServerName<'static>,
    pub tls: TlsConnector,
    pub limits: Arc<Limits>,
}

/// The owner's own limits, applied whatever the gateway asks for.
pub struct Limits {
    pub allowed_ports: HashSet<u16>,
    pub streams: Arc<Semaphore>,
    pub idle: Duration,
    /// 0 means unlimited.
    pub max_bytes_per_day: u64,
    /// (UTC day number, bytes relayed on that day)
    used_today: Mutex<(u64, u64)>,
}

impl Limits {
    pub fn new(allowed_ports: HashSet<u16>, max_streams: usize, idle: Duration, max_bytes_per_day: u64) -> Self {
        Self {
            allowed_ports,
            streams: Arc::new(Semaphore::new(max_streams)),
            idle,
            max_bytes_per_day,
            used_today: Mutex::new((0, 0)),
        }
    }

    /// Adds `n` bytes to today's total and reports whether the owner's daily
    /// limit still allows more.
    fn spend(&self, n: u64, today: u64) -> bool {
        let mut used = self.used_today.lock().unwrap();
        if used.0 != today {
            *used = (today, 0);
        }
        used.1 += n;
        self.max_bytes_per_day == 0 || used.1 < self.max_bytes_per_day
    }
}

fn utc_day() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs() / 86_400
}

#[derive(Default, Serialize, Deserialize)]
struct ControlMessage {
    #[serde(rename = "type")]
    kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    version: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    node_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    challenge: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    signature: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    denied_domains: Option<Vec<String>>,
}

#[derive(Deserialize)]
struct DialRequest {
    host: String,
    port: u16,
}

#[derive(Serialize)]
struct DialResponse {
    code: &'static str,
}

async fn write_frame<W: AsyncWrite + Unpin>(w: &mut W, v: &impl Serialize) -> Result<()> {
    let body = serde_json::to_vec(v)?;
    let mut frame = (body.len() as u32).to_be_bytes().to_vec();
    frame.extend_from_slice(&body);
    w.write_all(&frame).await?;
    w.flush().await?;
    Ok(())
}

async fn read_frame<T: DeserializeOwned, R: AsyncRead + Unpin>(r: &mut R, max: usize) -> Result<T> {
    let n = r.read_u32().await? as usize;
    if n == 0 || n > max {
        bail!("frame length {n} out of range 1..{max}");
    }
    let mut body = vec![0; n];
    r.read_exact(&mut body).await?;
    Ok(serde_json::from_slice(&body)?)
}

/// The gateway refused this node for good; reconnecting cannot help.
#[derive(Debug)]
pub struct Refused(pub String);

impl std::fmt::Display for Refused {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "the gateway refused this node: {}", self.0)
    }
}
impl std::error::Error for Refused {}

/// None until the gateway has sent the first list; nothing is dialled
/// before that.
type Policy = Arc<RwLock<Option<Denylist>>>;

/// Runs one tunnel until it ends. `on_ready` is called once logged in.
pub async fn run(cfg: &Config, on_ready: impl FnOnce()) -> Result<()> {
    let policy: Policy = Arc::default();
    let login = async {
        let tcp = TcpStream::connect(&cfg.gateway_addr).await.context("connecting to the gateway")?;
        tcp.set_nodelay(true)?;
        let tls = cfg.tls.connect(cfg.server_name.clone(), tcp).await.context("TLS handshake with the gateway")?;
        let cert = tls.get_ref().1.peer_certificates().and_then(|c| c.first()).context("the gateway sent no certificate")?;
        let fingerprint = Sha256::digest(cert);

        let mut mux_cfg = yamux::Config::default();
        mux_cfg.set_max_num_streams(256);
        mux_cfg.set_max_connection_receive_window(Some(64 << 20));
        let mut conn = yamux::Connection::new(tls.compat(), mux_cfg, yamux::Mode::Client);
        let control = poll_fn(|cx| conn.poll_new_outbound(cx)).await?;
        anyhow::Ok((conn, control, fingerprint))
    };
    let (mut conn, control, fingerprint) = timeout(LOGIN_TIMEOUT, login).await.context("connecting timed out")??;
    let mut control = control.compat();

    // Yamux only makes progress while the connection is polled, so it runs
    // as its own task. It ends when the tunnel closes, or when this
    // function returns and the guard aborts it.
    let (limits, streams_policy) = (cfg.limits.clone(), policy.clone());
    let mut driver = AbortOnDrop(tokio::spawn(async move {
        loop {
            match poll_fn(|cx| conn.poll_next_inbound(cx)).await {
                Some(Ok(stream)) => {
                    tokio::spawn(serve(stream.compat(), limits.clone(), streams_policy.clone()));
                }
                Some(Err(e)) => return Err(anyhow::Error::from(e)),
                None => return Ok(()),
            }
        }
    }));

    let login = async {
        write_frame(
            &mut control,
            &ControlMessage {
                kind: "hello".into(),
                version: Some(VERSION),
                node_id: Some(cfg.node_id.clone()),
                ..Default::default()
            },
        )
        .await?;
        let challenge = expect(read_frame(&mut control, MAX_CONTROL_FRAME).await?, "challenge")?;
        let challenge = B64.decode(challenge.challenge.context("empty challenge")?)?;
        if challenge.len() != 32 {
            bail!("challenge is not 32 bytes");
        }
        // Signing the certificate this node actually saw makes the proof
        // useless to anyone but the server holding that certificate.
        let message = [AUTH_CONTEXT, &challenge, &fingerprint, cfg.node_id.as_bytes()].concat();
        let signature = B64.encode(cfg.key.sign(&message).to_bytes());
        write_frame(
            &mut control,
            &ControlMessage { kind: "auth".into(), signature: Some(signature), ..Default::default() },
        )
        .await?;
        expect(read_frame(&mut control, MAX_CONTROL_FRAME).await?, "auth_ok")?;
        anyhow::Ok(())
    };
    timeout(LOGIN_TIMEOUT, login).await.context("login timed out")??;
    on_ready();

    let (mut from_gateway, mut to_gateway) = tokio::io::split(control);
    let updates = async {
        loop {
            let msg: ControlMessage = read_frame(&mut from_gateway, MAX_CONTROL_FRAME).await?;
            if msg.kind == "policy" {
                let domains = msg.denied_domains.unwrap_or_default();
                println!("egress policy received: {} denied domains", domains.len());
                *policy.write().unwrap() = Some(Denylist::new(domains));
            }
        }
        #[allow(unreachable_code)]
        anyhow::Ok(())
    };
    let heartbeats = async {
        let mut tick = interval(HEARTBEAT);
        loop {
            tick.tick().await;
            write_frame(&mut to_gateway, &ControlMessage { kind: "heartbeat".into(), ..Default::default() }).await?;
        }
        #[allow(unreachable_code)]
        anyhow::Ok(())
    };
    tokio::select! {
        r = &mut driver.0 => r?,
        r = updates => r,
        r = heartbeats => r,
    }
}

struct AbortOnDrop<T>(tokio::task::JoinHandle<T>);
impl<T> Drop for AbortOnDrop<T> {
    fn drop(&mut self) {
        self.0.abort();
    }
}

fn expect(msg: ControlMessage, kind: &str) -> Result<ControlMessage> {
    if msg.kind == "error" {
        let reason = msg.error.unwrap_or_default();
        if reason == "temporarily unavailable" {
            bail!("the gateway is {reason}");
        }
        return Err(Refused(reason).into());
    }
    if msg.kind != kind {
        bail!("expected {kind:?} from the gateway, got {:?}", msg.kind);
    }
    Ok(msg)
}

/// Handles one relayed connection.
async fn serve<S: AsyncRead + AsyncWrite + Unpin>(mut stream: S, limits: Arc<Limits>, policy: Policy) {
    let request = timeout(LOGIN_TIMEOUT, read_frame::<DialRequest, _>(&mut stream, MAX_DIAL_FRAME)).await;
    let Ok(Ok(request)) = request else { return };

    let permit = limits.streams.clone().try_acquire_owned();
    let dialled = if permit.is_err() || !limits.spend(0, utc_day()) {
        Err("busy")
    } else {
        dial(&request, &limits, &policy).await
    };
    let code = dialled.as_ref().err().copied().unwrap_or("");
    if code != "" {
        println!("refused {}:{} ({code})", request.host, request.port);
    }
    if write_frame(&mut stream, &DialResponse { code }).await.is_err() {
        return;
    }
    match dialled {
        Ok(target) => relay(stream, target, &limits).await,
        Err(_) => {
            // Dropping a yamux stream resets it, and a reset discards data
            // the gateway has not read yet, i.e. the answer just sent. So
            // close our side and wait for the gateway to close its own.
            let _ = stream.shutdown().await;
            let _ = timeout(DNS_TIMEOUT, drain(&mut stream)).await;
        }
    }
}

async fn drain(from: &mut (impl AsyncRead + Unpin)) -> Result<()> {
    tokio::io::copy(from, &mut tokio::io::sink()).await?;
    Ok(())
}

/// Applies the egress rules, then connects. The error is a protocol code.
async fn dial(req: &DialRequest, limits: &Limits, policy: &Policy) -> Result<TcpStream, &'static str> {
    match policy.read().unwrap().as_ref() {
        None => return Err("busy"),
        Some(denied) if denied.blocks(&req.host) => return Err("denied"),
        Some(_) => {}
    }
    if !limits.allowed_ports.contains(&req.port) {
        return Err("denied");
    }
    let addrs: Vec<SocketAddr> = timeout(DNS_TIMEOUT, tokio::net::lookup_host((req.host.as_str(), req.port)))
        .await
        .map_err(|_| "dns")?
        .map_err(|_| "dns")?
        .collect();
    let mut outcome = check_resolved(&addrs)?;
    let deadline = Instant::now() + CONNECT_TIMEOUT;
    // Connect to the addresses that were just checked, never to the name
    // again, so a second DNS answer cannot redirect the connection.
    for addr in addrs {
        match timeout(deadline.saturating_duration_since(Instant::now()), TcpStream::connect(addr)).await {
            Ok(Ok(target)) => {
                let _ = target.set_nodelay(true);
                return Ok(target);
            }
            Ok(Err(_)) => outcome = "connect",
            Err(_) => return Err("timeout"),
        }
    }
    Err(outcome)
}

/// One non-public address is enough to refuse the whole name: no honest
/// site mixes them, and it is how DNS rebinding looks.
fn check_resolved(addrs: &[SocketAddr]) -> Result<&'static str, &'static str> {
    if addrs.is_empty() {
        return Err("dns");
    }
    if addrs.iter().any(|a| !public_addr(a.ip())) {
        return Err("denied");
    }
    Ok("connect")
}

/// Copies both ways, passing on half-closes, until both sides finish, the
/// download fails, nothing moves for the idle limit or the daily limit is
/// reached.
async fn relay(stream: impl AsyncRead + AsyncWrite, target: impl AsyncRead + AsyncWrite, limits: &Limits) {
    let (mut from_gateway, to_gateway) = tokio::io::split(stream);
    let (from_target, to_target) = tokio::io::split(target);
    let start = Instant::now();
    let last_active = AtomicU64::new(0);
    let watchdog = async {
        let mut tick = interval((limits.idle / 4).max(Duration::from_millis(10)));
        loop {
            tick.tick().await;
            let last = Duration::from_millis(last_active.load(Ordering::Relaxed));
            if start.elapsed().saturating_sub(last) > limits.idle {
                return;
            }
        }
    };
    // A target may answer and hang up while the customer is still sending.
    // The rest of the upload is then discarded, not treated as a failure:
    // that would reset the stream and cut off the end of the answer.
    let upload = async {
        if pipe(&mut from_gateway, to_target, limits, start, &last_active).await.is_err() {
            drain(&mut from_gateway).await?;
        }
        Ok(())
    };
    let download = pipe(from_target, to_gateway, limits, start, &last_active);
    let both = async { tokio::try_join!(upload, download) };
    tokio::select! {
        _ = both => {}
        _ = watchdog => {}
    }
}

async fn pipe(
    mut from: impl AsyncRead + Unpin,
    mut to: impl AsyncWrite + Unpin,
    limits: &Limits,
    start: Instant,
    last_active: &AtomicU64,
) -> Result<()> {
    let mut buf = vec![0u8; 32 * 1024];
    loop {
        let n = from.read(&mut buf).await?;
        if n == 0 {
            to.shutdown().await?;
            return Ok(());
        }
        to.write_all(&buf[..n]).await?;
        last_active.store(start.elapsed().as_millis() as u64, Ordering::Relaxed);
        if !limits.spend(n as u64, utc_day()) {
            bail!("daily limit reached");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn limits(max_streams: usize, idle_ms: u64, per_day: u64) -> Arc<Limits> {
        Arc::new(Limits::new([80, 443].into(), max_streams, Duration::from_millis(idle_ms), per_day))
    }

    fn policy() -> Policy {
        Arc::new(RwLock::new(Some(Denylist::new(vec!["denied.example".into()]))))
    }

    /// Sends one dial request to `serve` and returns the code it answers.
    async fn ask(host: &str, port: u16, limits: Arc<Limits>, policy: Policy) -> String {
        let (mut gateway, node) = tokio::io::duplex(4096);
        tokio::spawn(serve(node, limits, policy));
        write_frame(&mut gateway, &serde_json::json!({ "host": host, "port": port })).await.unwrap();
        let reply: serde_json::Value = read_frame(&mut gateway, MAX_DIAL_FRAME).await.unwrap();
        reply["code"].as_str().unwrap().to_string()
    }

    #[tokio::test]
    async fn refuses_unsafe_targets_on_its_own() {
        // Numeric spellings of 127.0.0.1 are resolved by the system, so they
        // must be caught after resolution.
        for (host, port) in [
            ("127.0.0.1", 80),
            ("localhost", 443),
            ("169.254.169.254", 80),
            ("192.168.1.1", 443),
            ("::1", 443),
            ("2130706433", 80),
            ("127.1", 80),
            ("denied.example", 443),
            ("www.Denied.example.", 443),
            ("1.1.1.1", 22),
        ] {
            assert_eq!(ask(host, port, limits(1, 1000, 0), policy()).await, "denied", "{host}:{port}");
        }
    }

    #[tokio::test]
    async fn refuses_everything_until_a_policy_arrives_or_when_at_a_limit() {
        assert_eq!(ask("1.1.1.1", 443, limits(1, 1000, 0), Policy::default()).await, "busy");
        assert_eq!(ask("1.1.1.1", 443, limits(0, 1000, 0), policy()).await, "busy");
        let spent = limits(1, 1000, 100);
        spent.spend(100, utc_day());
        assert_eq!(ask("1.1.1.1", 443, spent, policy()).await, "busy");
    }

    #[test]
    fn one_private_address_refuses_the_name() {
        let a = |s: &str| s.parse::<SocketAddr>().unwrap();
        assert_eq!(check_resolved(&[a("1.1.1.1:443")]), Ok("connect"));
        assert_eq!(check_resolved(&[a("1.1.1.1:443"), a("10.0.0.1:443")]), Err("denied"));
        assert_eq!(check_resolved(&[]), Err("dns"));
    }

    #[test]
    fn daily_limit_resets_the_next_day() {
        let l = limits(1, 1000, 100);
        assert!(l.spend(99, 1));
        assert!(!l.spend(1, 1));
        assert!(l.spend(0, 2));
    }

    #[tokio::test]
    async fn relay_passes_half_close_and_all_bytes() {
        let (mut customer, node_side) = tokio::io::duplex(1024);
        let (target_side, mut target) = tokio::io::duplex(1024);
        let l = limits(1, 1000, 0);
        tokio::spawn(async move { relay(node_side, target_side, &l).await });
        tokio::spawn(async move {
            // The target answers only after it has seen the end of the request.
            let mut req = Vec::new();
            target.read_to_end(&mut req).await.unwrap();
            target.write_all(&req).await.unwrap();
        });
        let data = vec![7u8; 100];
        customer.write_all(&data).await.unwrap();
        customer.shutdown().await.unwrap();
        let mut got = Vec::new();
        customer.read_to_end(&mut got).await.unwrap();
        assert_eq!(got, data);
    }

    #[tokio::test]
    async fn answer_survives_a_target_that_hangs_up_during_the_upload() {
        let (customer, node_side) = tokio::io::duplex(64);
        let (target_side, mut target) = tokio::io::duplex(1 << 20);
        let l = limits(1, 1000, 0);
        let relayed = tokio::spawn(async move { relay(node_side, target_side, &l).await });
        target.write_all(&[9u8; 5000]).await.unwrap();
        drop(target);
        let (mut rx, mut tx) = tokio::io::split(customer);
        tokio::spawn(async move {
            for _ in 0..100 {
                tx.write_all(&[1u8; 100]).await.unwrap();
            }
            tx.shutdown().await.unwrap();
        });
        let mut got = Vec::new();
        rx.read_to_end(&mut got).await.unwrap();
        assert_eq!(got.len(), 5000);
        relayed.await.unwrap();
    }

    #[tokio::test]
    async fn relay_ends_when_idle() {
        let (_customer, node_side) = tokio::io::duplex(1024);
        let (target_side, _target) = tokio::io::duplex(1024);
        let l = limits(1, 50, 0);
        timeout(Duration::from_secs(5), relay(node_side, target_side, &l)).await.expect("idle relay never ended");
    }
}
