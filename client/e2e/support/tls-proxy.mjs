import fs from 'node:fs'
import http from 'node:http'
import https from 'node:https'
import net from 'node:net'
import path from 'node:path'

const tlsPort = Number(process.env.E2E_TLS_PORT)
const backendPort = Number(process.env.E2E_BACKEND_PORT)
const keyPath = process.env.E2E_KEY
const certPath = process.env.E2E_CERT
const pluginRepoDir = process.env.E2E_PLUGIN_REPO

function servePluginRepo(req, res) {
  if (!pluginRepoDir) return false
  const url = new URL(req.url ?? '/', 'https://localhost')
  if (!url.pathname.startsWith('/plugin-repo/')) return false
  if (req.method !== 'GET' && req.method !== 'HEAD') {
    res.writeHead(405, { Allow: 'GET, HEAD' })
    res.end()
    return true
  }
  const root = path.resolve(pluginRepoDir)
  const rel = decodeURIComponent(url.pathname.slice('/plugin-repo/'.length))
  const target = path.resolve(root, rel)
  if (target !== root && !target.startsWith(root + path.sep)) {
    res.writeHead(404)
    res.end()
    return true
  }
  fs.readFile(target, (err, data) => {
    if (err) {
      res.writeHead(404, { 'Content-Type': 'text/plain' })
      res.end('not found')
      return
    }
    const type = target.endsWith('.json')
      ? 'application/json'
      : target.endsWith('.tgz')
        ? 'application/gzip'
        : 'application/octet-stream'
    res.writeHead(200, { 'Content-Type': type, 'Cache-Control': 'no-store' })
    if (req.method === 'HEAD') res.end()
    else res.end(data)
  })
  return true
}

if (!Number.isInteger(tlsPort) || !Number.isInteger(backendPort) || !keyPath || !certPath) {
  console.error('tls-proxy: E2E_TLS_PORT, E2E_BACKEND_PORT, E2E_KEY and E2E_CERT are required')
  process.exit(2)
}

const server = https.createServer(
  { key: fs.readFileSync(keyPath), cert: fs.readFileSync(certPath) },
  (req, res) => {
    if (servePluginRepo(req, res)) return
    const headers = { ...req.headers }
    const upstream = http.request(
      {
        host: '127.0.0.1',
        port: backendPort,
        method: req.method,
        path: req.url,
        headers,
      },
      (upRes) => {
        res.writeHead(upRes.statusCode ?? 502, upRes.headers)
        upRes.pipe(res)
      },
    )
    upstream.on('error', () => {
      if (!res.headersSent) res.writeHead(502, { 'Content-Type': 'text/plain' })
      res.end('bad gateway')
    })
    req.pipe(upstream)
  },
)

server.on('upgrade', (req, socket, head) => {
  const upstream = net.connect(backendPort, '127.0.0.1', () => {
    let raw = `${req.method} ${req.url} HTTP/${req.httpVersion}\r\n`
    for (let i = 0; i < req.rawHeaders.length; i += 2) {
      raw += `${req.rawHeaders[i]}: ${req.rawHeaders[i + 1]}\r\n`
    }
    raw += '\r\n'
    upstream.write(raw)
    if (head && head.length > 0) upstream.write(head)
    upstream.pipe(socket)
    socket.pipe(upstream)
  })
  upstream.on('error', () => socket.destroy())
  socket.on('error', () => upstream.destroy())
})

server.on('error', (error) => {
  console.error(`tls-proxy: ${error.stack ?? error}`)
  process.exit(1)
})

server.listen(tlsPort, '127.0.0.1', () => {
  console.log(`tls-proxy listening on https://localhost:${tlsPort} -> http://127.0.0.1:${backendPort}`)
})

function shutdown() {
  server.close(() => process.exit(0))
  setTimeout(() => process.exit(1), 1000).unref()
}
process.on('SIGTERM', shutdown)
process.on('SIGINT', shutdown)
