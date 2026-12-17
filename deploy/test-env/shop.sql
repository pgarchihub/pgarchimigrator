-- A small shop that holds one of everything a database migration has to
-- move. Safe to run again: it starts from scratch.
DROP SCHEMA IF EXISTS shop CASCADE;
CREATE SCHEMA shop;
SET search_path = shop;

CREATE TYPE order_status AS ENUM ('new', 'paid', 'sent');

CREATE TABLE customers (
    id      bigserial PRIMARY KEY,
    email   text NOT NULL UNIQUE,
    created timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE orders (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    customer bigint NOT NULL REFERENCES customers (id),
    status   order_status NOT NULL DEFAULT 'new',
    total    numeric(12, 2) NOT NULL CHECK (total >= 0),
    changed  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX orders_customer ON orders (customer);
CREATE INDEX orders_open ON orders (changed) WHERE status <> 'sent';

CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.changed := now();
    RETURN NEW;
END $$;
CREATE TRIGGER orders_touch BEFORE UPDATE ON orders FOR EACH ROW EXECUTE FUNCTION touch();

INSERT INTO customers (email) SELECT 'customer' || n || '@example.com' FROM generate_series(1, 1000) n;
INSERT INTO orders (customer, status, total)
SELECT 1 + n % 1000, (ARRAY['new', 'paid', 'sent']::order_status[])[1 + n % 3], n % 500
FROM generate_series(1, 20000) n;

CREATE VIEW open_orders AS
SELECT o.id, c.email, o.total FROM orders o JOIN customers c ON c.id = o.customer WHERE o.status <> 'sent';
CREATE MATERIALIZED VIEW sales AS
SELECT customer, count(*) AS orders, sum(total) AS total FROM orders GROUP BY customer;
CREATE UNIQUE INDEX sales_customer ON sales (customer);
