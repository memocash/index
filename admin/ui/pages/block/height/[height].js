import Page from "../../../components/page";
import {useRouter} from "next/router";
import {useEffect, useState} from "react";
import {GetErrorMessage} from "../../../components/util/loading";
import {graphQL} from "../../../components/fetch";
import BlockDetail from "../../../components/block-detail";

const query = `
    query ($height: Int!, $start: Uint32) {
        block_by_height(height: $height) {
            hash
            height
            timestamp
            raw
            size
            tx_count
            txs(start: $start) {
                index
                tx {
                    hash
                }
            }
        }
    }
    `

export default function BlockHeight() {
    const router = useRouter()
    const [block, setBlock] = useState({
        hash: "",
        height: 0,
        timestamp: "",
        txs: [],
    })
    const [lastOffset, setLastOffset] = useState(0)
    const [offset, setOffset] = useState(0)
    const [loading, setLoading] = useState(true)
    const [errorMessage, setErrorMessage] = useState("")
    // The height and start the shown block (or error) was loaded for. While it
    // differs from the URL, a new block is loading.
    const [loadedKey, setLoadedKey] = useState(undefined)
    const {height, start} = router.query
    const key = height + ":" + (start || "")
    useEffect(() => {
        if (!router.isReady || !height) {
            return
        }
        const heightInt = parseInt(height)
        let ignore = false
        graphQL(query, {
            height: heightInt,
            start: start ? start : undefined,
        }).then(res => {
            if (res.ok) {
                return res.json()
            }
            return Promise.reject(res)
        }).then(data => {
            if (ignore) {
                return
            }
            setLoadedKey(key)
            if (data.errors && data.errors.length > 0) {
                setErrorMessage(GetErrorMessage(data.errors))
                setLoading(true)
                return
            }
            setErrorMessage("")
            setLoading(false)
            setBlock(data.data.block_by_height)
            setLastOffset(start ? parseInt(start) : 0)
            if (data.data.block_by_height.txs && data.data.block_by_height.txs.length > 0) {
                setOffset(data.data.block_by_height.txs[data.data.block_by_height.txs.length - 1].index + 1)
            }
        }).catch(res => {
            if (ignore) {
                return
            }
            setLoadedKey(key)
            setErrorMessage("error loading block")
            setLoading(true)
            console.log(res)
        })
        return () => {
            ignore = true
        }
    }, [router.isReady, height, start, key])
    const current = loadedKey === key
    return (
        <Page>
            <BlockDetail block={block} lastOffset={lastOffset} offset={offset}
                         hashLink={true} txPaginationPath={"/block/height/" + block.height}
                         loading={loading || !current} errorMessage={current ? errorMessage : ""}/>
        </Page>
    )
}
