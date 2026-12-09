import styles from '../../../styles/Home.module.css'
import Page from "../../../components/page";
import Link from "next/link";
import {useRouter} from "next/router";
import {useEffect, useState} from "react";
import {getUrl} from "../../../components/fetch";

export default function Topic() {
    const [item, setItem] = useState({Message: ""})
    const router = useRouter()
    const {shard, uid} = router.query
    const topic = router.query.topic || ""
    useEffect(() => {
        if (!router.isReady) {
            return
        }
        let ignore = false
        getUrl("/api/topic/item", {
            method: "POST",
            body: JSON.stringify({
                topic: topic,
                shard: shard,
                uid: uid,
            }),
        }).then(res => {
            if (res.ok) {
                return res.json()
            }
            return Promise.reject(res)
        }).then(data => {
            if (ignore) {
                return
            }
            setItem(data.Item)
        }).catch(err => {
            console.log(err)
        })
        return () => {
            ignore = true
        }
    }, [router.isReady, topic, shard, uid])
    return (
        <Page>
            <div>
                <h2 className={styles.subTitle}>
                    View Item
                </h2>
                <h4>
                    <Link href={{pathname: "/topic/" + topic}}>
                        {topic}
                    </Link>
                </h4>
                <p>{uid}</p>
                <div>
                    {item.Message}
                </div>
                <ul>
                    {item.Props && Object.keys(item.Props).map((key, i) => {
                        return (
                            <li key={i}>{key}: {(typeof item.Props[key] === "boolean") ?
                                (item.Props[key] ? "True" : "False") : item.Props[key]}</li>
                        )
                    })}
                </ul>
                <p>
                    <Link href={{pathname: "/topic/list"}}>
                        Back to List
                    </Link>
                </p>
            </div>
        </Page>
    )
}
