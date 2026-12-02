-- CRM: клиенты и их протезы. sso_username связывает клиента с учётной записью в Keycloak
CREATE TABLE customers (
    id           serial PRIMARY KEY,
    sso_username text UNIQUE NOT NULL,
    full_name    text NOT NULL,
    email        text,
    country      text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE prostheses (
    id            serial PRIMARY KEY,
    customer_id   int NOT NULL REFERENCES customers(id),
    serial_number text UNIQUE NOT NULL,
    model         text NOT NULL,
    installed_at  date NOT NULL
);

INSERT INTO customers (sso_username, full_name, email, country) VALUES
    ('prothetic1', 'Пётр Сидоренко', 'prothetic1@example.com', 'RU'),
    ('prothetic2', 'Анна Ковалёва', 'prothetic2@example.com', 'RU'),
    ('prothetic3', 'Игорь Мельников', 'prothetic3@example.com', 'RU'),
    ('john.doe', 'John Doe', 'john@example.com', 'US'),
    ('alex.johnson', 'Alex Johnson', 'alex@example.com', 'US');

INSERT INTO prostheses (customer_id, serial_number, model, installed_at) VALUES
    (1, 'BP-H2-0001', 'BionicHand H2', '2025-11-20'),
    (2, 'BP-H2-0002', 'BionicHand H2', '2026-01-15'),
    (2, 'BP-L1-0003', 'BionicLeg L1', '2026-03-02'),
    (3, 'BP-H3-0004', 'BionicHand H3', '2026-06-10'),
    (4, 'BP-H3-0005', 'BionicHand H3', '2026-02-01'),
    (5, 'BP-L1-0006', 'BionicLeg L1', '2026-04-18');

-- CDC: Debezium читает WAL под отдельной ролью, ей нужны только репликация и чтение двух таблиц
CREATE ROLE debezium WITH LOGIN REPLICATION PASSWORD 'debezium';
GRANT SELECT ON customers, prostheses TO debezium;
CREATE PUBLICATION crm_cdc FOR TABLE customers, prostheses;
