# Service databases and cross-service references

The backend uses seven service-owned databases: six PostgreSQL databases and one
TimescaleDB database for Market Data. **No foreign key crosses a database
boundary.** Services reference each other only by stored identifiers that are
checked through the owning service's HTTP API, or by copying immutable snapshots.

Diagrams reflect the migrations under `services/*/migrations/`.

## Overview

Dashed arrows are logical references (IDs or copied snapshots), never SQL joins.

```mermaid
flowchart LR
    subgraph AuthDB["PostgreSQL Auth"]
        users[(users)]
    end
    subgraph WorkspaceDB["PostgreSQL Workspace"]
        dashboards[(dashboards)]
    end
    subgraph WidgetsDB["PostgreSQL Widgets"]
        widgets[(widgets + widget_versions)]
    end
    subgraph StrategyDB["PostgreSQL Strategy"]
        strategies[(strategies + strategy_versions)]
    end
    subgraph MarketplaceDB["PostgreSQL Marketplace"]
        market[(market_items / versions / installations)]
    end
    subgraph MarketDataDB["TimescaleDB Market Data"]
        datasets[(md_datasets / versions / points)]
        public[["Public BTC / ETH / AAPL CSVs<br/>(files, not in the database)"]]
    end
    subgraph LabDB["PostgreSQL Lab"]
        runs[(lab_runs + lab_events)]
    end

    users -. "owner_id everywhere<br/>(session checked via Auth API)" .-> dashboards & widgets & strategies & market & datasets & runs
    dashboards -. "widget_id / version_id<br/>in widgets JSON" .-> widgets
    dashboards -. "market-… references" .-> market
    market -. "snapshot copied on publish" .-> widgets
    market -. "snapshot copied on publish" .-> strategies
    runs -. "strategy_version_id<br/>+ frozen source copy" .-> strategies
    runs -. "dataset_version_id<br/>+ frozen CSV copy" .-> datasets
    runs -. "public datasets" .-> public
```

## Tables

Solid lines are real foreign keys inside one database. Dotted lines are logical
references between databases.

```mermaid
erDiagram
    %% ---------- Auth ----------
    users ||--o| user_preferences : "user_id"
    users ||--o{ sessions : "user_id"
    sessions ||--o{ refresh_tokens : "session_id"
    users ||--o{ action_tokens : "verify / reset"
    users ||--o{ mail_outbox : "user_id"
    users ||--o{ api_keys : "user_id"
    users ||--o{ external_identities : "OAuth2"

    %% ---------- Workspace ----------
    users ||..o{ dashboards : "owner_id"

    %% ---------- Widgets ----------
    widgets ||--|{ widget_versions : "widget_id"
    users ||..o{ widgets : "owner_id (null = installed)"
    dashboards }o..o{ widget_versions : "widgets JSON array"

    %% ---------- Strategy ----------
    strategies ||--|{ strategy_versions : "strategy_id"
    strategy_versions |o--o{ strategy_versions : "restored_from"
    users ||..o{ strategies : "owner_id"

    %% ---------- Marketplace ----------
    market_items ||--|{ market_versions : "item_id"
    market_versions ||--o{ market_installations : "item_id, version_id"
    market_versions ||--o{ market_grants : "item_id, version_id"
    market_items ||--o{ market_reviews : "item_id"
    users ||..o{ market_items : "owner_id"
    market_items }o..|| widgets : "resource_id (kind=widget)"
    market_items }o..|| strategies : "resource_id (kind=strategy)"

    %% ---------- Market Data ----------
    md_datasets ||--|{ md_versions : "dataset_id"
    md_versions ||--o{ md_points : "dataset_id, version_id"
    md_datasets ||--o{ md_jobs : "dataset_id"
    md_versions ||--o{ md_jobs : "version_id"
    users ||..o{ md_datasets : "owner_id"

    %% ---------- Lab ----------
    lab_runs ||--o{ lab_events : "run_id"
    users ||..o{ lab_runs : "owner_id"
    users ||..o{ lab_requests : "owner_id (idempotency)"
    lab_runs }o..|| strategy_versions : "frozen source + parameters"
    lab_runs }o..|| md_versions : "frozen CSV + sha256"
    lab_workers ||..o{ lab_runs : "claim_token / lease"

    users {
        bigint id PK
        text email
        text password_hash
    }
    dashboards {
        text id PK
        bigint owner_id
        jsonb widgets
        jsonb layout
        bigint revision
    }
    strategy_versions {
        text id PK
        text strategy_id FK
        text source
        jsonb parameters
        jsonb parameter_schema
    }
    md_points {
        text dataset_id FK
        text version_id FK
        timestamptz ts
        numeric o_h_l_c_v
    }
    lab_runs {
        text id PK
        bigint owner_id
        text status
        jsonb input
        jsonb frozen
        jsonb result
    }
```

## Key points

- **Auth is the only identity source.** Other databases store an `owner_id` and
  validate the active session through Auth's API on every request.
- **Lab and Marketplace copy data instead of referencing it** (source code, CSV,
  snapshots). A backtest or installation stays reproducible even if the source
  changes or is archived.
- `lab_workers`, `oauth_states` and `lab_requests` are technical tables (worker
  heartbeats, in-flight OAuth2 flows, idempotency receipts).
- Public datasets are not stored in a database: they are checksum-pinned CSV
  files loaded by Market Data at startup.
