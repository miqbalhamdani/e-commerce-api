# Data Model & Schema Design
## SaaS Product & Category Management

**Version:** 1.0
**Date:** August 11, 2026
**Database:** PostgreSQL 16
**Related:** PRD v2.0, TDD v1.0

---

## 1. Entity Relationship Overview

```
organizations 1───* memberships *───1 users
organizations 1───1 subscriptions
organizations 1───* invitations
organizations 1───* categories (self-referencing parent_id, depth ≤ 2)
organizations 1───* products
products      *───* categories        (via product_categories)
products      1───* product_images
organizations 1───* import_jobs / export_jobs
organizations 1───* activity_logs
```

All tenant-owned tables include `organization_id` and are protected by Row-Level Security.

---

## 2. Conventions

- Primary keys: `uuid` (v7 preferred for index locality), default `gen_random_uuid()`.
- Timestamps: `created_at`, `updated_at` as `timestamptz`, UTC.
- Money: `numeric(12,2)`; single currency (USD) — no currency column by design.
- Soft delete only where needed (`archived` status), hard delete otherwise.
- Naming: snake_case, plural table names.

---

## 3. Schema (DDL)

### 3.1 Identity & Tenancy

```sql
CREATE TABLE users (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email           citext NOT NULL UNIQUE,
  password_hash   text,                          -- NULL if OAuth-only
  google_id       text UNIQUE,
  full_name       text NOT NULL,
  email_verified_at timestamptz,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE organizations (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name        text NOT NULL,
  slug        citext NOT NULL UNIQUE,
  logo_url    text,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TYPE member_role AS ENUM ('admin', 'manager', 'viewer');

CREATE TABLE memberships (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  user_id         uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role            member_role NOT NULL DEFAULT 'viewer',
  created_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (organization_id, user_id)
);
CREATE INDEX idx_memberships_user ON memberships(user_id);

CREATE TYPE invitation_status AS ENUM ('pending', 'accepted', 'expired', 'revoked');

CREATE TABLE invitations (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  email           citext NOT NULL,
  role            member_role NOT NULL DEFAULT 'viewer',
  token_hash      text NOT NULL UNIQUE,
  status          invitation_status NOT NULL DEFAULT 'pending',
  invited_by      uuid NOT NULL REFERENCES users(id),
  expires_at      timestamptz NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (organization_id, email, status) DEFERRABLE INITIALLY IMMEDIATE
);
```

### 3.2 Billing

```sql
CREATE TYPE plan_code AS ENUM ('free', 'starter', 'pro');
CREATE TYPE subscription_status AS ENUM ('active', 'past_due', 'canceled');

CREATE TABLE subscriptions (
  id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id        uuid NOT NULL UNIQUE REFERENCES organizations(id) ON DELETE CASCADE,
  plan                   plan_code NOT NULL DEFAULT 'free',
  status                 subscription_status NOT NULL DEFAULT 'active',
  stripe_customer_id     text UNIQUE,
  stripe_subscription_id text UNIQUE,
  current_period_end     timestamptz,
  created_at             timestamptz NOT NULL DEFAULT now(),
  updated_at             timestamptz NOT NULL DEFAULT now()
);
```

Plan limits live in application config (`plans.ts`), not the database:

| plan | max_products | max_categories | max_users |
|---|---|---|---|
| free | 50 | 10 | 1 |
| starter | 1,000 | ∞ | 3 |
| pro | 10,000 | ∞ | 10 |

### 3.3 Categories

```sql
CREATE TYPE category_status AS ENUM ('active', 'archived');

CREATE TABLE categories (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  parent_id       uuid REFERENCES categories(id) ON DELETE RESTRICT,
  name            text NOT NULL,
  slug            citext NOT NULL,
  description     text,
  image_url       text,
  depth           smallint NOT NULL DEFAULT 0 CHECK (depth BETWEEN 0 AND 2),
  sort_order      integer NOT NULL DEFAULT 0,
  status          category_status NOT NULL DEFAULT 'active',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (organization_id, slug),
  UNIQUE (organization_id, name)
);
CREATE INDEX idx_categories_org_parent ON categories(organization_id, parent_id, sort_order);
```

Notes:
- `depth` maintained by the category store (parent.depth + 1); CHECK enforces the 3-level cap.
- `ON DELETE RESTRICT` on parent_id: children must be moved/deleted first.

### 3.4 Products

```sql
CREATE TYPE product_status AS ENUM ('draft', 'active', 'archived');

CREATE TABLE products (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id   uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  name              text NOT NULL,
  sku               citext NOT NULL,
  description       text,                              -- rich text (sanitized HTML)
  price             numeric(12,2) NOT NULL DEFAULT 0 CHECK (price >= 0),
  compare_at_price  numeric(12,2) CHECK (compare_at_price >= 0),
  cost              numeric(12,2) CHECK (cost >= 0),
  status            product_status NOT NULL DEFAULT 'draft',
  tags              text[] NOT NULL DEFAULT '{}',
  search_vector     tsvector GENERATED ALWAYS AS (
                      setweight(to_tsvector('simple', coalesce(name,'')), 'A') ||
                      setweight(to_tsvector('simple', coalesce(sku::text,'')), 'A') ||
                      setweight(to_tsvector('english', coalesce(description,'')), 'B')
                    ) STORED,
  created_by        uuid REFERENCES users(id),
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (organization_id, sku)
);

CREATE INDEX idx_products_org_status   ON products(organization_id, status);
CREATE INDEX idx_products_org_updated  ON products(organization_id, updated_at DESC);
CREATE INDEX idx_products_org_price    ON products(organization_id, price);
CREATE INDEX idx_products_search       ON products USING GIN (search_vector);
CREATE INDEX idx_products_tags         ON products USING GIN (tags);
CREATE INDEX idx_products_name_trgm    ON products USING GIN (name gin_trgm_ops);
CREATE INDEX idx_products_sku_trgm     ON products USING GIN ((sku::text) gin_trgm_ops);
```

### 3.5 Product ↔ Category (Many-to-Many)

```sql
CREATE TABLE product_categories (
  product_id      uuid NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  category_id     uuid NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  PRIMARY KEY (product_id, category_id)
);
CREATE INDEX idx_pc_category ON product_categories(category_id);
CREATE INDEX idx_pc_org      ON product_categories(organization_id);
```

`organization_id` is denormalized here so RLS applies directly to the join table.

### 3.6 Product Images

```sql
CREATE TABLE product_images (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  product_id      uuid NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  storage_key     text NOT NULL,           -- S3 object key (original)
  url             text NOT NULL,           -- CDN URL
  thumb_url       text,
  alt_text        text,
  sort_order      integer NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_images_product ON product_images(product_id, sort_order);
-- Max 10 images per product enforced in the media store (and optionally a trigger).
```

### 3.7 Import / Export Jobs

```sql
CREATE TYPE job_status AS ENUM ('queued', 'processing', 'completed',
                                'completed_with_errors', 'failed');

CREATE TABLE import_jobs (
  id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id  uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  created_by       uuid NOT NULL REFERENCES users(id),
  source_file_key  text NOT NULL,
  column_mapping   jsonb NOT NULL,          -- {"csv_col": "product_field", ...}
  status           job_status NOT NULL DEFAULT 'queued',
  total_rows       integer,
  processed_rows   integer NOT NULL DEFAULT 0,
  success_rows     integer NOT NULL DEFAULT 0,
  error_rows       integer NOT NULL DEFAULT 0,
  error_report_key text,                    -- S3 key of error CSV
  started_at       timestamptz,
  finished_at      timestamptz,
  created_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE export_jobs (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  created_by      uuid NOT NULL REFERENCES users(id),
  filters         jsonb NOT NULL DEFAULT '{}',
  status          job_status NOT NULL DEFAULT 'queued',
  file_key        text,
  finished_at     timestamptz,
  created_at      timestamptz NOT NULL DEFAULT now()
);
```

### 3.8 Activity Log

```sql
CREATE TYPE activity_action AS ENUM ('created', 'updated', 'deleted',
                                     'archived', 'restored', 'imported');
CREATE TYPE activity_entity AS ENUM ('product', 'category');

CREATE TABLE activity_logs (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  user_id         uuid REFERENCES users(id),
  entity_type     activity_entity NOT NULL,
  entity_id       uuid NOT NULL,
  action          activity_action NOT NULL,
  diff            jsonb,                    -- {"field": {"old": x, "new": y}}
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_activity_entity ON activity_logs(organization_id, entity_type, entity_id, created_at DESC);
CREATE INDEX idx_activity_org    ON activity_logs(organization_id, created_at DESC);
```

### 3.9 Auth Support Tables

```sql
CREATE TABLE refresh_tokens (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token_hash  text NOT NULL UNIQUE,
  expires_at  timestamptz NOT NULL,
  revoked_at  timestamptz,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TYPE otp_purpose AS ENUM ('email_verification', 'password_reset');

CREATE TABLE one_time_tokens (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  purpose    otp_purpose NOT NULL,
  token_hash text NOT NULL UNIQUE,
  expires_at timestamptz NOT NULL,
  used_at    timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
```

---

## 4. Row-Level Security

Applied to every tenant-owned table (categories, products, product_categories, product_images, import_jobs, export_jobs, activity_logs, memberships, invitations, subscriptions):

```sql
ALTER TABLE products ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON products
  USING (organization_id = current_setting('app.current_org')::uuid)
  WITH CHECK (organization_id = current_setting('app.current_org')::uuid);
```

The API sets the tenant per request:

```sql
SET LOCAL app.current_org = '<org uuid from JWT>';
```

Application connects as a non-superuser role without `BYPASSRLS`.

---

## 5. Key Queries

**Category tree with product counts**
```sql
SELECT c.*, COALESCE(pc.cnt, 0) AS product_count
FROM categories c
LEFT JOIN (
  SELECT category_id, count(*) AS cnt
  FROM product_categories GROUP BY category_id
) pc ON pc.category_id = c.id
ORDER BY c.depth, c.sort_order;
```

**Product search + filters**
```sql
SELECT p.*
FROM products p
WHERE p.search_vector @@ websearch_to_tsquery('simple', $1)
  AND ($2::product_status IS NULL OR p.status = $2)
  AND ($3::numeric IS NULL OR p.price >= $3)
  AND ($4::numeric IS NULL OR p.price <= $4)
  AND ($5::text[] IS NULL OR p.tags && $5)
  AND ($6::uuid IS NULL OR EXISTS (
        SELECT 1 FROM product_categories pc
        WHERE pc.product_id = p.id AND pc.category_id = $6))
ORDER BY p.updated_at DESC
LIMIT $7 OFFSET $8;
```

---

## 6. Data Integrity Rules (Store Layer)

| Rule | Enforcement |
|---|---|
| SKU unique per org | DB unique constraint + friendly 409 |
| Category depth ≤ 3 levels | Store check + DB CHECK on depth |
| Delete category with products | Store returns conflict → 409; require reassign or detach |
| Delete category with children | DB RESTRICT; require moving children |
| Max 10 images/product | Store check |
| Plan limits (products/categories/users) | checkPlanLimit helper before insert; 402 response |
| Compare-at ≥ price (warning only) | UI validation, non-blocking |

---

## 7. Migration & Seed Strategy

- golang-migrate; plain SQL forward-only migrations reviewed in PR; RLS policies included in migrations.
- Seed script: demo org, 3 users (one per role), 3-level category tree, 100 sample products.
- CI runs the tenant-isolation test suite against every migration.
