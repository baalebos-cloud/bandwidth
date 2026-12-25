-- Phase 3a: relay tunnel and customer ingress.

-- Domains no node may connect to on behalf of a customer. An entry covers
-- the domain itself and every subdomain. The gateway polls this list,
-- enforces it, and pushes it to every connected node, which enforces it
-- again on its own.
CREATE TABLE IF NOT EXISTS egress_denied_domains (
    domain VARCHAR(253) PRIMARY KEY, -- lower case, no trailing dot
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Government and military names are never a legitimate target for this
-- platform. Bank login pages and known abuse targets are added by an
-- operator through POST /v1/admin/egress-denylist.
INSERT INTO egress_denied_domains (domain, reason) VALUES
    ('gov.ng', 'government'),
    ('mil.ng', 'military'),
    ('gov', 'government'),
    ('mil', 'military')
ON CONFLICT (domain) DO NOTHING;
