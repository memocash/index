import {DevHost, LiveHost, LiveSvHost} from "./config";

export const ServerSelectKey = "server-select"
export const ServerSelectDev = "dev"
export const ServerSelectLive = "live"
export const ServerSelectLiveSv = "live-sv"

// The server selection is read once, when the page loads: each tab keeps the
// server it loaded with (so tabs can use different servers), and the selector
// and every request in the tab use this same value. Changing the selection
// reloads the tab.
const serverSelect = typeof window === 'undefined' ? "" :
    (localStorage.getItem(ServerSelectKey) || ServerSelectLive)

export function getServerSelect() {
    return serverSelect
}

function getGraphHost() {
    switch (getServerSelect()) {
        case ServerSelectDev:
            return DevHost
        case ServerSelectLiveSv:
            return LiveSvHost
        default:
            return LiveHost
    }
}

export async function graphQL(query, variables) {
    return await getUrl("/api/graphql", {
        method: "POST",
        body: JSON.stringify({query, variables}),
    }, true)
}

export async function getUrl(url, options, graph=false) {
    if (!options) {
        options = {}
    }
    if (options.headers === undefined) {
        options.headers = {}
    }
    options.headers.server = graph ? getGraphHost() : "http://127.0.0.1:26768"
    return await fetch(url, options)
}
