"""
Fraud-scoring service. Loads the trained model and scores one session at a
time via HTTP. Called synchronously by the control plane's FinalizeSession —
if this service is unreachable or slow, the control plane still finalizes
the session (money movement must never block on a fraud model being up),
it just records the session as unscored.
"""
from flask import Flask, request, jsonify
import hmac
import joblib
import json
import math
import os

BASE = os.path.dirname(os.path.abspath(__file__))
MODEL_PATH = os.path.join(BASE, "fraud_model.joblib")
META_PATH = os.path.join(BASE, "model_metadata.json")

app = Flask(__name__)

_model = None
_meta = None

def load_model():
    global _model, _meta
    _model = joblib.load(MODEL_PATH)
    with open(META_PATH) as f:
        _meta = json.load(f)
    print(f"Loaded fraud model {_meta['version']} (test ROC-AUC {_meta['test_roc_auc']})")

# ---------------------------------------------------------------------------
# Configuration guard: /score is an internal endpoint, called only by the
# control plane with Authorization: Bearer INTERNAL_SERVICE_KEY. Outside
# APP_ENV=dev the service refuses to start without a strong key.
# ---------------------------------------------------------------------------
APP_ENV = os.environ.get("APP_ENV", "production")
INTERNAL_SERVICE_KEY = os.environ.get("INTERNAL_SERVICE_KEY", "")
MIN_SECRET_LEN = 32


def check_config():
    if APP_ENV == "dev":
        if not INTERNAL_SERVICE_KEY:
            print("WARNING: INTERNAL_SERVICE_KEY not set; /score will reject every call (APP_ENV=dev).")
        return
    key = INTERNAL_SERVICE_KEY
    if not key or "DEMO-ONLY-INSECURE" in key or len(key) < MIN_SECRET_LEN:
        raise SystemExit(
            "refusing to start: INTERNAL_SERVICE_KEY must be set to a random value of at least "
            f"{MIN_SECRET_LEN} characters outside APP_ENV=dev"
        )


check_config()
load_model()

FLAG_THRESHOLD = 0.5  # score above this trips ml_fraud_flag; tune against real outcomes later

@app.route("/health", methods=["GET"])
def health():
    return jsonify({"status": "ok", "model_version": _meta["version"]})

app.config["MAX_CONTENT_LENGTH"] = 16 * 1024


def _authorized():
    header = request.headers.get("Authorization", "")
    if not INTERNAL_SERVICE_KEY or not header.startswith("Bearer "):
        return False
    return hmac.compare_digest(header[len("Bearer "):].encode(), INTERNAL_SERVICE_KEY.encode())


class BadInput(ValueError):
    pass


def _number(body, name, default, lo, hi):
    value = body.get(name, default)
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise BadInput(f"{name} must be a number")
    value = float(value)
    if not math.isfinite(value) or value < lo or value > hi:
        raise BadInput(f"{name} must be between {lo} and {hi}")
    return value


@app.route("/score", methods=["POST"])
def score():
    if not _authorized():
        return jsonify({"error": "invalid internal service key"}), 401
    body = request.get_json(silent=True)
    if not isinstance(body, dict):
        return jsonify({"error": "JSON object body required"}), 400
    try:
        gateway_bytes = _number(body, "gateway_confirmed_bytes", 0, 0, 2**63)
        client_bytes = _number(body, "client_reported_bytes", 0, 0, 2**63)
        trust = _number(body, "node_trust_score", 50.0, 0, 100)
        age_hours = _number(body, "node_age_hours", 1.0, 0, 1e7)
        sessions = _number(body, "sessions_last_hour", 0, 0, 1e6)
        dc = body.get("is_datacenter_asn", False)
        if not isinstance(dc, bool):
            raise BadInput("is_datacenter_asn must be a boolean")
    except BadInput as e:
        return jsonify({"error": str(e)}), 400

    byte_mismatch_ratio = min(abs(gateway_bytes - client_bytes) / max(gateway_bytes, 1.0), 1.0)
    features = {
        "byte_mismatch_ratio": byte_mismatch_ratio,
        "node_trust_score": trust,
        "node_age_hours_log": math.log1p(age_hours),
        "sessions_last_hour": int(sessions),
        "gateway_bytes_log": math.log1p(gateway_bytes),
        "is_datacenter_asn_signal": int(dc),
    }

    X = [[features[col] for col in _meta["feature_order"]]]
    proba = float(_model.predict_proba(X)[0][1])
    flagged = proba >= FLAG_THRESHOLD

    return jsonify({
        "score": round(proba, 5),
        "flagged": flagged,
        "model_version": _meta["version"],
        "features": features,
    })


if __name__ == "__main__":
    port = int(os.environ.get("PORT", 8082))
    app.run(host="0.0.0.0", port=port)
