# syntax=docker/dockerfile:1
# The web app of a release (issue #396, part 4): the server Next writes for
# itself (next.config.ts, output "standalone"), with only what it needs. In a
# release an edge stands in front of it and sends /api/ to the API itself
# (backend/deployments/release/Caddyfile), so this server forwards nothing.
# Nothing about where it runs is built in, and the gallery of components is not
# built: that needs GEMBO_GALLERY=1, which nothing here sets.
#
# The Node version is the one of .nvmrc: change them together.
FROM node:22.23.5-alpine@sha256:4e5e4d771c83a7427bf92fa7706b43a3bb0e0374ff2583319a4af2e46e05e694 AS build
WORKDIR /app
ENV NEXT_TELEMETRY_DISABLED=1

COPY package.json package-lock.json .npmrc ./
RUN npm ci

COPY . .
RUN GEMBO_STANDALONE=1 npm run build

FROM node:22.23.5-alpine@sha256:4e5e4d771c83a7427bf92fa7706b43a3bb0e0374ff2583319a4af2e46e05e694 AS web
WORKDIR /app
ENV NODE_ENV=production NEXT_TELEMETRY_DISABLED=1 HOSTNAME=0.0.0.0 PORT=3000
# The server, what a page loads, and the files served as they are.
COPY --from=build /app/.next/standalone ./
COPY --from=build /app/.next/static ./.next/static
COPY --from=build /app/public ./public
USER node
EXPOSE 3000
CMD ["node", "server.js"]
