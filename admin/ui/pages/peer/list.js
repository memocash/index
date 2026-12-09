import Page from "../../components/page";
import Pagination from "../../components/util/pagination";
import {useEffect, useState} from "react";
import Link from 'next/link';
import styles from '../../styles/list.module.css';
import homeStyles from "../../styles/Home.module.css";
import dropdownStyles from '../../styles/dropdown.module.css';
import {useRouter} from 'next/router';

function List() {
    // The last finished request: which filter it was for, and its peers or error.
    const [result, setResult] = useState({filter: undefined, peers: [], error: ""})
    const PageLimit = 10
    const router = useRouter()
    // The filter and page live in the URL (?filter=, ?page=), so reloads, links
    // and Back/Forward all show the matching rows. The page is clamped to the
    // current result.
    const filterValue = router.query.filter || "all"
    // Only the active filter's own result is shown: until it arrives the page is
    // loading, so rows or errors from another filter never show under this one.
    const current = result.filter === filterValue
    const allPeers = current ? result.peers : []
    const totalPages = Math.max(1, Math.ceil(allPeers.length / PageLimit))
    const currentPage = Math.min(Math.max(parseInt(router.query.page) || 1, 1), totalPages)
    const peers = allPeers.slice((currentPage - 1) * PageLimit, currentPage * PageLimit)

    const setFilterValue = (filter) => {
        router.push({
            pathname: window.location.pathname,
            query: filter === "all" ? {} : {filter: filter},
        })
    }

    useEffect(() => {
        if (!router.isReady) {
            return
        }
        let ignore = false
        fetch("/api/peers", {
            method: "POST",
            body: JSON.stringify({
                filter: filterValue,
            })
        }).then(res => {
            if (res.ok) {
                return res.json()
            }
            return Promise.reject(res)
        }).then(data => {
            if (ignore) {
                return
            }
            setResult({filter: filterValue, peers: data.Peers || [], error: ""})
        }).catch(err => {
            // A rejected Response is an HTTP error; anything else (a network
            // failure, bad JSON) is reported by its message.
            // If the error body itself fails to arrive, report the status alone.
            const message = err instanceof Response ?
                err.text().then(
                    msg => <>Code: {err.status}<br/>Message: {msg}</>,
                    () => <>Code: {err.status}</>) :
                Promise.resolve(String(err))
            message.then(error => {
                if (ignore) {
                    return
                }
                setResult({filter: filterValue, peers: [], error: error})
            })
        })
        return () => {
            ignore = true
        }
    }, [router.isReady, filterValue])

    const onPageChanged = (page) => {
        if (page === currentPage) {
            return
        }
        let searchParams = new URLSearchParams(window.location.search);
        searchParams.set("page", page)
        router.push({
            pathname: window.location.pathname,
            search: searchParams.toString(),
        })
    }

    return (
        <Page>
            <div>
                <h2 className={homeStyles.subTitle}>
                    Peer List
                </h2>
                <div>
                    <select className={dropdownStyles.select} onChange={e => setFilterValue(e.target.value)}
                            value={filterValue}>
                        <option value={"all"}>All</option>
                        <option value={"attempted"}>Attempted</option>
                        <option value={"successes"}>Successes</option>
                    </select>
                </div>
                {!current || result.error ?
                    <>{current ?
                        <>Error: {result.error}</>
                        :
                        <>Loading...</>
                    }</>
                    :
                    <div>
                        <ul className={styles.list}>
                            {peers.map((peer, key) => (
                                <li key={key}>
                                    <Link href={{
                                        pathname: "/peer/view",
                                        query: {
                                            ip: peer.Ip,
                                            port: peer.Port
                                        }
                                    }}>
                                        {peer.Ip}:{peer.Port} - {peer.Time} - {peer.Status}
                                    </Link>
                                </li>
                            ))}
                        </ul>
                        <Pagination totalRecords={allPeers.length} pageLimit={PageLimit} pageNeighbours={1}
                                    currentPage={currentPage} onPageChanged={onPageChanged}/>
                    </div>
                }
            </div>
        </Page>
    )
}

export default List
