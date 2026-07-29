FROM node:24-alpine AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY tsconfig.json tsconfig.app.json tsconfig.node.json vite.config.ts index.html ./
COPY src ./src
RUN npm run build

FROM nginxinc/nginx-unprivileged:1.29-alpine
# The image envsubsts /etc/nginx/templates/*.template into conf.d at startup.
# Only ${BRACED} names that exist in the environment are substituted, so nginx's
# own $host and $uri are left alone.
ENV CONTROL_PLANE_HOST=control-plane:8080 \
    CONTROL_PLANE_RESOLVER=127.0.0.11
COPY nginx.conf.template /etc/nginx/templates/default.conf.template
COPY --from=build /app/dist /usr/share/nginx/html
EXPOSE 8080

