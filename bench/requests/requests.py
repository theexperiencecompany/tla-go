"""Three requests that each claim a key in a store, then write twice."""

import tla_py as tla


class Store:
    def __init__(self) -> None:
        self.keys: dict[str, int] = {"claims": 0, "started": 0, "done": 0}

    async def incr(self, key: str) -> int:
        self.keys[key] += 1
        return self.keys[key]


db = Store()
tla.environment(db)


@tla.max_calls(3)
async def request() -> None:
    if await db.incr("claims") > 2:
        return
    await db.incr("started")
    await db.incr("done")


def bounded() -> bool:
    return db.keys["done"] <= db.keys["started"]
