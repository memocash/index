import styles from "../styles/Home.module.css";
import Head from "next/head";
import Link from 'next/link';
import {useSyncExternalStore} from "react";
import {
    getServerSelect,
    ServerSelectDev,
    ServerSelectKey,
    ServerSelectLive,
    ServerSelectLiveSv,
} from "./fetch";

// The selector shows the selection fetch.js read when this page loaded, the
// same value every request uses. localStorage only exists in the browser, so
// the server render reads it as unset.
const subscribeSelect = () => () => {}
const getServerSnapshot = () => ""

export default function Page(props) {
    const selectValue = useSyncExternalStore(subscribeSelect, getServerSelect, getServerSnapshot)

    const selectChange = (e) => {
        const val = e.target.value
        if (![ServerSelectDev, ServerSelectLive, ServerSelectLiveSv].includes(val)) {
            throw "select host value not recognized: " + val
        }
        if (val === selectValue) {
            return
        }
        // Reload so the page refetches everything from the new server.
        localStorage.setItem(ServerSelectKey, val)
        window.location.reload()
    }

    return (
        <div className={styles.container}>
            <Head>
                <title>Index</title>
                <link rel="icon" href="/favicon.ico"/>
            </Head>
            <main className={styles.main}>
                <div className={styles.sidebar}>
                    <div className={styles.header}>
                        <h1 className={styles.title}>
                            <Link href="/">
                                Index
                            </Link>
                        </h1>
                    </div>
                    <h3>Explore</h3>
                    <ul>
                        <li>
                            <Link href="/hello">
                                Hello
                            </Link>
                        </li>
                        <li>
                            <Link href="/tx/aa3c2117090349ae08fba883c2f70548b502957ffed8e18c0a5ca8e0b6761cf8">
                                Transaction
                            </Link>
                        </li>
                        <li>
                            <Link href="/address/1Pzdrdoj2NC25GMWknYn18eHYuvLoZ6dpv">
                                Address
                            </Link>
                        </li>
                        <li>
                            <Link href="/tx/double-spends">
                                Double Spends
                            </Link>
                        </li>
                        <li>
                            <Link href="/block/list">
                                Blocks
                            </Link>
                        </li>
                        <li>
                            <Link href="/graphql">
                                GraphQL
                            </Link>
                        </li>
                    </ul>
                    <h3>Peer</h3>
                    <ul>
                        <li>
                            <Link href="/tx/broadcast">
                                Broadcast
                            </Link>
                        </li>
                        <li>
                            <Link href="/peer/list">
                                Peer List
                            </Link>
                        </li>
                        <li>
                            <Link href="/peer/report">
                                Peer Report
                            </Link>
                        </li>
                    </ul>
                    <h3>Storage</h3>
                    <ul>
                        <li>
                            <Link href="/topic/list">
                                Topic List
                            </Link>
                        </li>
                    </ul>
                    <div>
                        <label htmlFor="server-select">Server:</label>
                        &nbsp;
                        <select id={"server-select"} value={selectValue} onChange={selectChange}>
                            <option value={ServerSelectLive}>Live</option>
                            <option value={ServerSelectLiveSv}>Live SV</option>
                            <option value={ServerSelectDev}>Dev</option>
                        </select>
                    </div>
                </div>
                <div className={styles.content}>
                    {props.children}
                </div>
            </main>
            <footer className={styles.footer}>
            </footer>
        </div>
    )
}
