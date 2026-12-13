"""Unit tests for the scoring API. Requires a trained model
(run `python train.py` first; CI does this)."""
import os
import sys

KEY = "test-internal-service-key-0123456789abcdef"
os.environ["APP_ENV"] = "dev"
os.environ["INTERNAL_SERVICE_KEY"] = KEY
AUTH = {"Authorization": f"Bearer {KEY}"}

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app as fraud_app  # noqa: E402


def client():
    return fraud_app.app.test_client()


def test_health_reports_model_version():
    r = client().get("/health")
    assert r.status_code == 200
    assert r.get_json()["model_version"] == fraud_app._meta["version"]


GOOD = {
    "gateway_confirmed_bytes": 10_000_000, "client_reported_bytes": 10_000_000,
    "node_trust_score": 70, "node_age_hours": 500, "sessions_last_hour": 1,
    "is_datacenter_asn": False,
}


def test_score_requires_internal_key():
    assert client().post("/score", json=GOOD).status_code == 401
    assert client().post("/score", json=GOOD, headers={"Authorization": "Bearer wrong"}).status_code == 401


def test_score_rejects_bad_input():
    for bad in [[], {"gateway_confirmed_bytes": "lots"}, {"node_trust_score": 1000},
                {"is_datacenter_asn": "yes"}, {"node_age_hours": -1}]:
        r = client().post("/score", json=bad, headers=AUTH)
        assert r.status_code == 400, bad


def test_score_returns_probability_and_features():
    r = client().post("/score", headers=AUTH, json={
        "gateway_confirmed_bytes": 10_000_000, "client_reported_bytes": 10_000_000,
        "node_trust_score": 70, "node_age_hours": 500, "sessions_last_hour": 1,
        "is_datacenter_asn": False,
    })
    assert r.status_code == 200
    body = r.get_json()
    assert 0.0 <= body["score"] <= 1.0
    assert set(body["features"]) == set(fraud_app._meta["feature_order"])
