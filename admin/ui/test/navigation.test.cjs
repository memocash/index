// Browser tests for navigation state in the admin UI. API calls are stubbed in
// the browser, so no GraphQL or admin server is needed.
//
// Run against a production build:
//   npm run build && npx next start -p 3105 &
//   npx playwright install chromium   # once
//   npm run test:e2e                  # BASE_URL overrides http://127.0.0.1:3105
const {test, before, after} = require("node:test")
const assert = require("node:assert/strict")
const {chromium} = require("playwright")

const base = process.env.BASE_URL || "http://127.0.0.1:3105"

let browser
before(async () => {
    browser = await chromium.launch()
})
after(async () => {
    await browser.close()
})

async function withContext(fn) {
    const context = await browser.newContext()
    try {
        await fn(context)
    } finally {
        await context.close()
    }
}

const Hosts = {dev: "http://127.0.0.1:26770", live: "https://graph.cash"}

// Opens a tab that loads with the given stored server selection.
async function tabOn(context, server, path) {
    const page = await context.newPage()
    await page.addInitScript(value => {
        if (!sessionStorage.getItem("seeded")) {
            localStorage.setItem("server-select", value)
            sessionStorage.setItem("seeded", "1")
        }
    }, server)
    await page.route("**/api/graphql", route => route.fulfill({
        json: {data: {blocks: [], source: route.request().headers().server}},
    }))
    await page.goto(base + path)
    await page.waitForFunction(v => document.querySelector("#server-select").value === v, server)
    return page
}

// Switches the selection in this tab, which reloads it.
async function selectServer(page, server) {
    await Promise.all([
        page.waitForEvent("load"),
        page.locator("#server-select").selectOption(server),
    ])
}

async function nextGraphQLHost(page, action) {
    const request = page.waitForRequest("**/api/graphql")
    await action()
    return (await request).headers().server
}

// Each tab keeps the server it loaded with, so tabs can use different servers;
// a change made in another tab applies here only after this tab reloads.
test("each tab keeps the server it loaded with until it reloads", () => withContext(async context => {
    const devTab = await tabOn(context, "dev", "/graphql")
    await devTab.locator("form textarea").first().fill("{ source }")

    const liveTab = await context.newPage()
    await liveTab.route("**/api/graphql", route => route.fulfill({json: {data: {blocks: []}}}))
    await liveTab.goto(base)
    await selectServer(liveTab, "live")
    assert.equal(await nextGraphQLHost(liveTab, () =>
        liveTab.getByRole("link", {name: "Blocks", exact: true}).click()), Hosts.live)

    assert.equal(await devTab.locator("#server-select").inputValue(), "dev", "selector unchanged")
    assert.equal(await devTab.locator("form textarea").first().inputValue(), "{ source }", "input kept")
    assert.equal(await nextGraphQLHost(devTab, () =>
        devTab.getByRole("button", {name: "Run"}).click()), Hosts.dev, "Run still uses dev")
    assert.equal(await nextGraphQLHost(devTab, () =>
        devTab.getByRole("link", {name: "Blocks", exact: true}).click()), Hosts.dev, "navigation still uses dev")

    const host = nextGraphQLHost(devTab, () => devTab.reload())
    assert.equal(await host, Hosts.live, "after reload the tab uses the stored selection")
    assert.equal(await devTab.locator("#server-select").inputValue(), "live")
}))

test("changing the server in a tab reloads it onto the new server", () => withContext(async context => {
    const page = await tabOn(context, "live", "/block/list")
    const host = nextGraphQLHost(page, () => selectServer(page, "dev"))
    assert.equal(await host, Hosts.dev)
    assert.equal(await page.locator("#server-select").inputValue(), "dev")
}))

test("a server change in another tab keeps an unsent broadcast draft", () => withContext(async context => {
    const page = await tabOn(context, "dev", "/tx/broadcast")
    const input = page.locator("form textarea")
    await input.fill("draft-raw-transaction")
    const other = await context.newPage()
    await other.goto(base)
    await selectServer(other, "live")
    assert.equal(await input.inputValue(), "draft-raw-transaction")
    assert.equal(await page.locator("#server-select").inputValue(), "dev")
}))

// An earlier run's late response, success or failure, never replaces a newer
// run's output in the GraphQL editor.
for (const firstOutcome of ["result", "error"]) {
    test("a late " + firstOutcome + " from an earlier Run never replaces a newer Run's output", () =>
        withContext(async context => {
            const page = await tabOn(context, "dev", "/graphql")
            let releaseFirst
            const firstGate = new Promise(resolve => {
                releaseFirst = resolve
            })
            let firstSent
            const firstDone = new Promise(resolve => {
                firstSent = resolve
            })
            let runs = 0
            await page.route("**/api/graphql", async route => {
                const run = ++runs
                if (run > 1) {
                    return route.fulfill({json: {data: {run: "Second result"}}})
                }
                await firstGate
                if (firstOutcome === "error") {
                    await route.fulfill({status: 500, body: "boom"})
                } else {
                    await route.fulfill({json: {data: {run: "First result"}}})
                }
                firstSent()
            })
            try {
                await page.locator("form textarea").first().fill("{ run }")
                await page.getByRole("button", {name: "Run"}).click()
                await page.getByRole("button", {name: "Run"}).click()
                await page.getByText("Second result").waitFor()
                releaseFirst()
                await firstDone
                await page.waitForTimeout(500)
                assert.equal(await page.getByText("First result").count(), 0)
                assert.equal(await page.getByText("Error running query").count(), 0)
                assert.equal(await page.getByText("Second result").isVisible(), true)
            } finally {
                releaseFirst()
            }
        }))
}

async function peerPage(context) {
    const page = await context.newPage()
    await page.route("**/api/peers", route => {
        const {filter} = route.request().postDataJSON()
        return route.fulfill({
            json: {
                Peers: Array.from({length: filter === "all" ? 25 : 3}, (_, i) => ({
                    Ip: "192.0.2." + (i + 1), Port: 8333, Status: filter,
                })),
            },
        })
    })
    return page
}

const peerLink = (page, n, filter) =>
    page.getByRole("link", {name: new RegExp("192\\.0\\.2\\." + n + ":8333.*" + filter)})
const activePage = page => page.locator("a[class*=pageLinkActive]").innerText()
const filterSelect = page => page.locator("select:not(#server-select)")

test("peer list: Back and Forward across a filter change keep page and filter in step", () => withContext(async context => {
    const page = await peerPage(context)
    await page.goto(base + "/peer/list")
    await page.getByRole("link", {name: "2", exact: true}).click()
    await page.waitForURL("**/peer/list?page=2")
    await peerLink(page, 11, "all").waitFor()
    await filterSelect(page).selectOption("successes")
    await page.waitForURL("**/peer/list?filter=successes")
    await peerLink(page, 1, "successes").waitFor()

    await page.goBack()
    await page.waitForURL("**/peer/list?page=2")
    await peerLink(page, 11, "all").waitFor()
    assert.equal(await peerLink(page, 1, "all").count(), 0, "Back to ?page=2 shows page 2, not page 1")
    assert.equal(await activePage(page), "2")
    assert.equal(await filterSelect(page).inputValue(), "all")

    await page.goForward()
    await page.waitForURL("**/peer/list?filter=successes")
    await peerLink(page, 1, "successes").waitFor()
    assert.equal(await filterSelect(page).inputValue(), "successes")
}))

test("peer list: a direct link to page 2 shows page 2", () => withContext(async context => {
    const page = await peerPage(context)
    await page.goto(base + "/peer/list?page=2")
    await peerLink(page, 11, "all").waitFor()
    assert.equal(await peerLink(page, 20, "all").count(), 1)
    assert.equal(await peerLink(page, 1, "all").count(), 0)
    assert.equal(await peerLink(page, 21, "all").count(), 0)
    assert.equal(await activePage(page), "2")
}))

test("peer list: a page past the end is clamped to the last page", () => withContext(async context => {
    const page = await peerPage(context)
    await page.goto(base + "/peer/list?page=9")
    await peerLink(page, 21, "all").waitFor()
    assert.equal(await peerLink(page, 25, "all").count(), 1)
    assert.equal(await activePage(page), "3")
}))

// A failed reload must show its own error, not the previous filter's rows, and
// a later successful load must replace the error.
test("peer list: a failed reload after Back shows its error, then recovers", () => withContext(async context => {
    const page = await context.newPage()
    let allRequests = 0
    await page.route("**/api/peers", route => {
        const {filter} = route.request().postDataJSON()
        if (filter === "all" && ++allRequests === 2) {
            return route.fulfill({status: 503, body: "Peer service unavailable"})
        }
        return route.fulfill({
            json: {Peers: [{Ip: "192.0.2.1", Port: 8333, Status: filter}]},
        })
    })
    await page.goto(base + "/peer/list")
    await peerLink(page, 1, "all").waitFor()
    await filterSelect(page).selectOption("successes")
    const successesPeer = peerLink(page, 1, "successes")
    await successesPeer.waitFor()

    const failed = page.waitForResponse(response =>
        response.url().endsWith("/api/peers") && response.status() === 503)
    await page.goBack()
    await failed
    assert.equal(await filterSelect(page).inputValue(), "all")
    await page.getByText("Peer service unavailable").waitFor({timeout: 5000})
    assert.equal(await successesPeer.isVisible(), false, "rows from the previous filter are hidden")
    assert.equal(await peerLink(page, 1, "all").count(), 0)

    await page.goForward()
    await successesPeer.waitFor()
    await page.goBack()
    await peerLink(page, 1, "all").waitFor()
    assert.equal(await page.getByText("Peer service unavailable").count(), 0, "error cleared after recovery")
}))

// An HTTP error whose body fails to arrive still ends loading with an error.
test("peer list reports an HTTP error even if its response body fails", () => withContext(async context => {
    const page = await context.newPage()
    const unhandled = []
    page.on("pageerror", error => unhandled.push(error.message))
    await page.addInitScript(() => {
        const fetch = window.fetch.bind(window)
        window.fetch = (url, options) => {
            if (url !== "/api/peers") return fetch(url, options)
            const body = new ReadableStream({
                start(controller) {
                    controller.error(new TypeError("Response body interrupted"))
                },
            })
            return Promise.resolve(new Response(body, {status: 503}))
        }
    })
    await page.goto(base + "/peer/list")
    await page.getByText("Code: 503").waitFor({timeout: 5000})
    assert.equal(await page.getByText("Loading...").count(), 0)
    assert.deepEqual(unhandled, [])
}))

// Topic page: Update always fetches exactly once, whether it changes the query
// (by navigating) or repeats the one shown (to retry a failure or refresh).
async function topicPage(context, respond) {
    const page = await context.newPage()
    const requests = []
    await page.route("**/api/topic/view", route => {
        requests.push(route.request().postDataJSON())
        return respond(route, requests.length)
    })
    return {page, requests}
}

const topicItem = (page, uid) => page.getByRole("link", {name: uid, exact: true})

test("topic: Update retries the same query after a failed load", () => withContext(async context => {
    const {page, requests} = await topicPage(context, (route, n) => n === 1 ?
        route.fulfill({status: 503, body: "Unavailable"}) :
        route.fulfill({json: {Items: [{Shard: 0, Uid: "recovered"}]}}))
    const first = page.waitForResponse("**/api/topic/view")
    await page.goto(base + "/topic/example")
    assert.equal((await first).status(), 503)
    await page.getByRole("button", {name: "Update"}).click()
    await topicItem(page, "recovered").waitFor()
    assert.equal(requests.length, 2)
}))

test("topic: Update refreshes an unchanged query once", () => withContext(async context => {
    const {page, requests} = await topicPage(context, (route, n) =>
        route.fulfill({json: {Items: [{Shard: 1, Uid: "load-" + n}]}}))
    await page.goto(base + "/topic/example?shard=1&start=abc")
    await topicItem(page, "load-1").waitFor()
    await page.getByRole("button", {name: "Update"}).click()
    await topicItem(page, "load-2").waitFor()
    await page.waitForTimeout(300)
    assert.equal(requests.length, 2)
    assert.deepEqual(requests[1], {topic: "example", shard: "1", start: "abc"})
    assert.equal(new URL(page.url()).search, "?shard=1&start=abc")
}))

test("topic: Update with a new start navigates and fetches once", () => withContext(async context => {
    const {page, requests} = await topicPage(context, (route, n) =>
        route.fulfill({json: {Items: [{Shard: 1, Uid: "load-" + n}]}}))
    await page.goto(base + "/topic/example?shard=1")
    await topicItem(page, "load-1").waitFor()
    await page.locator('input[type="text"]').fill("next")
    await page.getByRole("button", {name: "Update"}).click()
    await page.waitForURL("**/topic/example?start=next&shard=1")
    await topicItem(page, "load-2").waitFor()
    await page.waitForTimeout(300)
    assert.equal(requests.length, 2)
    assert.deepEqual(requests[1], {topic: "example", shard: "1", start: "next"})
}))

// An empty shard in the URL (?shard=) means all shards, on load and on Update.
test("topic: an empty shard requests all shards, on load and on Update", () => withContext(async context => {
    const {page, requests} = await topicPage(context, (route, n) =>
        route.fulfill({json: {Items: [{Shard: 0, Uid: "load-" + n}]}}))
    await page.goto(base + "/topic/example?shard=")
    await topicItem(page, "load-1").waitFor()
    await page.getByRole("button", {name: "Update"}).click()
    await topicItem(page, "load-2").waitFor()
    assert.equal(requests.length, 2)
    assert.equal(requests[0].shard, -1, "load requests all shards")
    assert.equal(requests[1].shard, -1, "Update requests all shards")
}))
