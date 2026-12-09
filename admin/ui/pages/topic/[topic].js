import styles from '../../styles/Home.module.css'
import Page from "../../components/page";
import Link from "next/link";
import {useRouter} from "next/router";
import {useEffect, useRef, useState} from "react";
import {getUrl} from "../../components/fetch";

export default function Topic() {
    const startRef = useRef()
    const shardRef = useRef()
    const [topicData, setTopicData] = useState({
        Items: [],
    })
    const router = useRouter()
    const {start, shard} = router.query
    const topic = router.query.topic || ""
    // Bumped when Update is submitted for the query already shown, so the same
    // query is fetched again (to retry a failure or refresh).
    const [refresh, setRefresh] = useState(0)
    useEffect(() => {
        if (!router.isReady) {
            return
        }
        if (start && start.length) {
            startRef.current.value = start
        }
        if (shard && shard.length) {
            shardRef.current.value = shard
        }
        // An empty or missing shard means all shards (-1). An empty string
        // would reach the admin server as shard 0.
        let data = {
            topic: topic,
            shard: shard && shard.length ? shard : -1,
        }
        if (start !== undefined) {
            data.start = start
        }
        let ignore = false
        getUrl("/api/topic/view", {
            method: "POST",
            body: JSON.stringify(data),
        }).then(res => {
            if (res.ok) {
                return res.json()
            }
            return Promise.reject(res)
        }).then(data => {
            if (ignore) {
                return
            }
            setTopicData(data)
        }).catch(err => {
            console.log(err)
        })
        return () => {
            ignore = true
        }
    }, [router.isReady, topic, shard, start, refresh])
    const formSubmit = (e) => {
        e.preventDefault()
        let query = {}
        if (startRef.current.value.length) {
            query.start = startRef.current.value
        }
        if (shardRef.current.value.length) {
            query.shard = shardRef.current.value
        }
        // An unchanged query would leave the URL, and so the fetch effect's
        // inputs, the same: refetch it directly instead.
        if ((query.start || undefined) === (start || undefined) &&
            (query.shard || undefined) === (shard || undefined)) {
            setRefresh(n => n + 1)
            return
        }
        router.push({
            pathname: "/topic/" + topic,
            query: query,
        })
    }
    return (
        <Page>
            <div>
                <h2 className={styles.subTitle}>
                    View Topic
                </h2>
                <h4>
                    <Link href={{pathname: "/topic/" + topic}}>
                        {topic}
                    </Link>
                </h4>
                <form onSubmit={formSubmit}>
                    <label>Start UID: <input type={"text"} ref={startRef}/></label>
                    &nbsp;&nbsp;
                    <label>Shard (empty=all): <input type={"number"} ref={shardRef}/></label>
                    &nbsp;
                    <input type={"submit"} value={"Update"}/>
                </form>
                {topicData.Items && topicData.Items.map((item, key) => (
                    <p key={key}>{item.Shard}: <Link href={{
                        pathname: "/topic/" + topic + "/" + item.Uid,
                        query: {shard: item.Shard},
                    }}>{item.Uid}</Link></p>
                ))}
                <p>
                    <Link href={{pathname: "/topic/list"}}>
                        Back to List
                    </Link> &middot; {topicData.Items && topicData.Items.length &&
                    <Link href={{
                        pathname: "/topic/" + topic, query: {
                            shard: topicData.Items[topicData.Items.length - 1].Shard,
                            start: topicData.Items[topicData.Items.length - 1].Uid,
                        }
                    }}>
                        Next Page
                    </Link>
                    }
                </p>
            </div>
        </Page>
    )
}
