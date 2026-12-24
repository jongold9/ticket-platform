CREATE TABLE IF NOT EXISTS events (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name           text        NOT NULL,
    price_cents    integer     NOT NULL CHECK (price_cents >= 0),
    sale_starts_at timestamptz NOT NULL,
    starts_at      timestamptz NOT NULL,
    seats          integer     NOT NULL,
    -- The waiting room, see queue.go. Buyers with a rank up to admitted_through may buy.
    draw_at          timestamptz NOT NULL CHECK (draw_at <= sale_starts_at),
    last_rank        bigint      NOT NULL DEFAULT 0,
    admitted_through bigint      NOT NULL DEFAULT 0,
    -- Counted by one replica a second for all of them, so they may be a moment old.
    early            bigint      NOT NULL DEFAULT 0, -- buyers waiting for the draw
    free             integer     NOT NULL DEFAULT 0, -- seats that can be held now
    unsold           integer     NOT NULL DEFAULT 0, -- free seats and those on hold
    counted_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS queue (
    event_id  bigint      NOT NULL REFERENCES events,
    buyer     text        NOT NULL,
    network   text        NOT NULL,
    joined_at timestamptz NOT NULL DEFAULT now(),
    rank      bigint,
    PRIMARY KEY (event_id, buyer)
);
CREATE INDEX IF NOT EXISTS queue_unranked ON queue (event_id) WHERE rank IS NULL;

CREATE TABLE IF NOT EXISTS orders (
    id         uuid PRIMARY KEY,
    event_id   bigint      NOT NULL REFERENCES events,
    buyer      text        NOT NULL,
    quantity   integer     NOT NULL CHECK (quantity > 0),
    expires_at timestamptz NOT NULL,
    paid_at    timestamptz
);
CREATE INDEX IF NOT EXISTS orders_buyer ON orders (event_id, buyer);

-- One row per seat, created with the event. A seat belongs to at most one order by construction.
-- It is free if it is not sold and held_until has passed, so no job has to release holds. A seat that was
-- never held has -infinity and not NULL: "held_until <= now()" is then one range of the index below. With
-- "IS NULL OR" every search went on through all seats on hold, and the sale stalled when seats got scarce.
CREATE TABLE IF NOT EXISTS seats (
    event_id   bigint  NOT NULL REFERENCES events,
    number     integer NOT NULL,
    order_id   uuid REFERENCES orders,
    held_until timestamptz NOT NULL DEFAULT '-infinity',
    sold       boolean NOT NULL DEFAULT false,
    PRIMARY KEY (event_id, number),
    CHECK (NOT sold OR order_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS seats_unsold ON seats (event_id, held_until, number) WHERE NOT sold;
-- Every change of a seat leaves a dead entry at the front of this index. Remove them often.
ALTER TABLE seats SET (autovacuum_vacuum_scale_factor = 0, autovacuum_vacuum_threshold = 5000);
CREATE INDEX IF NOT EXISTS seats_order ON seats (order_id);
