"""Unit tests for the scoring API. Requires a trained model
(run `python train.py` first; CI does this)."""
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app as fraud_app  # noqa: E402


def client():
    return fraud_app.app.test_client()


def test_health_reports_model_version():
    r = client().get("/health")
    assert r.status_code == 200
    assert r.get_json()["model_version"] == fraud_app._meta["version"]


def test_score_returns_probability_and_features():
    r = client().post("/score", json={
        "gateway_confirmed_bytes": 10_000_000, "client_reported_bytes": 10_000_000,
        "node_trust_score": 70, "node_age_hours": 500, "sessions_last_hour": 1,
        "is_datacenter_asn": False,
    })
    assert r.status_code == 200
    body = r.get_json()
    assert 0.0 <= body["score"] <= 1.0
    assert set(body["features"]) == set(fraud_app._meta["feature_order"])
