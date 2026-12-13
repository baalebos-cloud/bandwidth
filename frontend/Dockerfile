# syntax=docker/dockerfile:1
# Serves the three static frontends on their usual ports (8090/8091/8092).
FROM nginx:1.27-alpine
COPY nginx/frontends.conf /etc/nginx/conf.d/default.conf
COPY admin-console/ /srv/admin-console/
COPY wallet-dashboard/ /srv/wallet-dashboard/
COPY enterprise-portal/ /srv/enterprise-portal/
EXPOSE 8090 8091 8092
HEALTHCHECK --interval=5s --timeout=3s --retries=12 CMD wget -qO- http://127.0.0.1:8090/ >/dev/null || exit 1
