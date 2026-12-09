// FROM: https://github.com/do-community/build-react-pagination-demo
import styles from './pagination.module.css';

const LEFT_PAGE = 'LEFT';
const RIGHT_PAGE = 'RIGHT';

/**
 * Helper method for creating a range of numbers
 * range(1, 5) => [1, 2, 3, 4, 5]
 */
const range = (from, to, step = 1) => {
    let i = from;
    const range = [];

    while (i <= to) {
        range.push(i);
        i += step;
    }

    return range;
}

/**
 * Pagination is controlled: the caller owns the current page (the peer list
 * keeps it in the URL) and is told which page was picked via onPageChanged(page).
 * Keeping no state of its own means the control always matches the rows shown,
 * including after Back/Forward or a direct link to ?page=N.
 */
export default function Pagination({totalRecords, pageLimit = 30, pageNeighbours = 0, currentPage, onPageChanged}) {
    const limit = typeof pageLimit === 'number' ? pageLimit : 30
    const records = typeof totalRecords === 'number' ? totalRecords : 0
    // pageNeighbours can be: 0, 1 or 2
    const neighbours = typeof pageNeighbours === 'number' ? Math.max(0, Math.min(pageNeighbours, 2)) : 0
    const totalPages = Math.ceil(records / limit)

    if (!records || totalPages === 1) return null

    const gotoPage = page => {
        onPageChanged(Math.max(1, Math.min(page, totalPages)))
    }

    const handleClick = page => evt => {
        evt.preventDefault()
        gotoPage(page)
    }

    const handleMoveLeft = evt => {
        evt.preventDefault()
        gotoPage(currentPage - (neighbours * 2) - 1)
    }

    const handleMoveRight = evt => {
        evt.preventDefault()
        gotoPage(currentPage + (neighbours * 2) + 1)
    }

    const pages = fetchPageNumbers(totalPages, currentPage, neighbours)

    return (
        <nav>
            <ul className={styles.pagination}>
                {pages.map((page, index) => {
                    if (page === LEFT_PAGE) return (
                        <li key={index} className={styles.pageItem}>
                            <a className={styles.pageLink} href="#" onClick={handleMoveLeft}>
                                <span>&laquo;</span>
                            </a>
                        </li>
                    )
                    if (page === RIGHT_PAGE) return (
                        <li key={index} className={styles.pageItem}>
                            <a className={styles.pageLink} href="#" onClick={handleMoveRight}>
                                <span>&raquo;</span>
                            </a>
                        </li>
                    )
                    return (
                        <li key={index} className={styles.pageItem}>
                            <a className={currentPage === page ? styles.pageLinkActive : styles.pageLink}
                               href="#" onClick={handleClick(page)}>{page}</a>
                        </li>
                    )
                })}
            </ul>
        </nav>
    )
}

/**
 * Let's say we have 10 pages and we set pageNeighbours to 2
 * Given that the current page is 6
 * The pagination control will look like the following:
 *
 * (1) < {4 5} [6] {7 8} > (10)
 *
 * (x) => terminal pages: first and last page(always visible)
 * [x] => represents current page
 * {...x} => represents page neighbours
 */
function fetchPageNumbers(totalPages, currentPage, pageNeighbours) {
    /**
     * totalNumbers: the total page numbers to show on the control
     * totalBlocks: totalNumbers + 2 to cover for the left(<) and right(>) controls
     */
    const totalNumbers = (pageNeighbours * 2) + 3
    const totalBlocks = totalNumbers + 2

    if (totalPages > totalBlocks) {
        const startPage = Math.max(2, currentPage - pageNeighbours)
        const endPage = Math.min(totalPages - 1, currentPage + pageNeighbours)

        let pages = range(startPage, endPage)

        /**
         * hasLeftSpill: has hidden pages to the left
         * hasRightSpill: has hidden pages to the right
         * spillOffset: number of hidden pages either to the left or to the right
         */
        const hasLeftSpill = startPage > 2
        const hasRightSpill = (totalPages - endPage) > 1
        const spillOffset = totalNumbers - (pages.length + 1)

        switch (true) {
            // handle: (1) < {5 6} [7] {8 9} (10)
            case (hasLeftSpill && !hasRightSpill): {
                const extraPages = range(startPage - spillOffset, startPage - 1)
                pages = [...extraPages, ...pages]
                break
            }
            // handle: (1) {2 3} [4] {5 6} > (10)
            case (!hasLeftSpill && hasRightSpill): {
                const extraPages = range(endPage + 1, endPage + spillOffset)
                pages = [...pages, ...extraPages]
                break
            }
            // handle: (1) < {4 5} [6] {7 8} > (10)
            case (hasLeftSpill && hasRightSpill):
            default: {
                pages = [...pages]
                break
            }
        }

        return [LEFT_PAGE, 1, ...pages, totalPages, RIGHT_PAGE]
    }

    return range(1, totalPages)
}
