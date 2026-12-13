# syntax=docker/dockerfile:1
# Serves the three static frontends on their usual ports (8090/8091/8092).
FROM nginx:1.27-alpine
COPY nginx/frontends.conf /etc/nginx/conf.d/default.conf
COPY admin-console/index.html /srv/admin-console/index.html
COPY wallet-dashboard/index.html /srv/wallet-dashboard/index.html
COPY enterprise-portal/index.html /srv/enterprise-portal/index.html
EXPOSE 8090 8091 8092
HEALTHCHECK --interval=5s --timeout=3s --retries=12 CMD wget -qO- http://127.0.0.1:8090/ >/dev/null || exit 1
