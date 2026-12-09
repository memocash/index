import Page from "../../components/page";
import {useRouter} from "next/router";
import {useEffect, useState} from "react";
import {GetErrorMessage} from "../../components/util/loading";
import {graphQL} from "../../components/fetch";
import BlockDetail from "../../components/block-detail";

const query = `
    query ($hash: Hash!, $start: Uint32) {
        block(hash: $hash) {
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

export default function LockHash() {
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
    const {hash, start} = router.query
    useEffect(() => {
        if (!router.isReady) {
            return
        }
        let ignore = false
        graphQL(query, {
            hash: hash,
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
            if (data.errors && data.errors.length > 0) {
                setErrorMessage(GetErrorMessage(data.errors))
                setLoading(true)
                return
            }
            setLoading(false)
            setBlock(data.data.block)
            setLastOffset(start ? parseInt(start) : 0)
            if (data.data.block.txs && data.data.block.txs.length > 0) {
                setOffset(data.data.block.txs[data.data.block.txs.length - 1].index + 1)
            }
        }).catch(res => {
            if (ignore) {
                return
            }
            setErrorMessage("error loading block")
            setLoading(true)
            console.log(res)
        })
        return () => {
            ignore = true
        }
    }, [router.isReady, hash, start])
    return (
        <Page>
            <BlockDetail block={block} lastOffset={lastOffset} offset={offset}
                         hashLink={false} txPaginationPath={"/block/" + block.hash}
                         loading={loading} errorMessage={errorMessage}/>
        </Page>
    )
}
