// A headless browser outside the measured container. Prints "open" when the page is up, then
// (Inspector) connects to the MCP server by the Inspector's own deep link and prints "connected".
// Stays open until stdin closes.
import { createRequire } from 'node:module'
const { chromium } = createRequire(process.env.PW + '/')('playwright-core')
const [kind, port, token] = process.argv.slice(2)
const b = await chromium.launch({ headless: true })
const p = await b.newPage()
await p.goto(`http://localhost:${port}/`, { waitUntil: 'load' })
await p.waitForTimeout(1500)
console.log('open')
process.stdin.on('data', async () => {
  if (kind === 'inspector') {
    const u = encodeURIComponent('http://127.0.0.1:3001/mcp')
    await p.goto(`http://localhost:${port}/?serverUrl=${u}&transport=http&autoConnect=${token}`)
    await p.waitForSelector('[data-deeplink="parsed"][data-status="connected"]', { timeout: 30000 })
      .then(() => console.log('connected'), async e => console.log('FAILED ' + e.message.slice(0, 200)))
  } else console.log('ok')
  if (process.env.SHOT) await p.screenshot({ path: process.env.SHOT, type: 'jpeg', quality: 70 })
})
process.stdin.on('end', async () => { await b.close(); process.exit(0) })
