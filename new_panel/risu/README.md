# Risu panel

A static React and Vite frontend for the Risu daemon. The build emits an operator dashboard at `index.html` and an anonymous status page at `status.html`.

## Build and preview

Use Bun 1.3.14 or later.

```sh
cd new_panel/risu
bun install --frozen-lockfile
bun run build
bun run preview -- --host 127.0.0.1
```

The operator dashboard opens with labeled sample data. Choose **Connect probe** and enter the daemon’s origin and a token configured under `access.tokens`. The browser remembers the origin and keeps the token in session storage scoped to that origin.

## Host the static pages

Publish the contents of `dist/` on a static host. Relative asset URLs support subdirectory hosting. The operator views use URL fragments, so they work with a plain file server.

- For same-origin hosting, serve these files from the panel URL and forward `/api/v1/` on that origin to `risud`. Leave API event responses unbuffered so the live stream can deliver updates.
- For separate hosting, add the panel’s exact origin to `risu.cors_origins` on the daemon. Serve both the panel and the daemon over HTTPS for remote access.
- To share a public status page, enable `access.public_status` on the daemon and set `published: true` on the relevant resources. Use `status.html` for same-origin hosting or `status.html?api=https%3A%2F%2Frisu.example.net` for a separate API origin. The public page uses the anonymous status endpoints.

The daemon’s embedded panel and build targets are independent of this directory.
