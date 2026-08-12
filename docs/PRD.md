# Product Requirements Document (PRD)
## SaaS Application — Product & Category Management
### Scope: Back-Office + Landing Page (Single Phase)

**Version:** 2.0
**Date:** August 11, 2026
**Status:** Final Draft
**Owner:** Product Team

---

## 1. Overview

### 1.1 Purpose
This document defines the requirements for a multi-tenant SaaS application that enables businesses to create, organize, and manage their product catalog through **Products** and **Categories**. The release consists of two deliverables only:

1. **Landing Page** — public marketing site to explain the product, show pricing, and convert visitors into signups.
2. **Back-Office (Admin Dashboard)** — the authenticated application where tenants manage their catalog, team, and subscription.

### 1.2 Scope Decisions (Confirmed)
- ❌ **No custom fields/attributes** — products use a fixed, predefined schema.
- ❌ **No multi-currency** — single currency per deployment (default: USD, configurable at system level).
- ❌ **No e-commerce integrations** — no Shopify, WooCommerce, or third-party sync. The catalog is self-contained.
- ✅ **All features ship in one phase** — no v1.1/v2.0 roadmap split.
- ✅ **Deliverables are Back-Office and Landing Page only** — no storefront, no mobile apps.

### 1.3 Goals
- Provide an intuitive back-office to manage products and categories at scale.
- Support multi-tenant architecture with strict data isolation per organization.
- Enable team collaboration with role-based access control.
- Deliver fast search, filtering, bulk operations, and CSV import/export.
- Convert visitors via a clear, fast landing page with pricing and signup.

### 1.4 Non-Goals
- Payment checkout / storefront for end customers
- Inventory forecasting or stock movements
- Custom fields, multi-currency, third-party integrations
- Public REST API and webhooks
- Native mobile apps (responsive web only)

---

## 2. Target Users & Personas

| Persona | Role | Needs |
|---|---|---|
| **Admin (Owner)** | Business owner / manager | Full control: billing, users, settings, all catalog operations |
| **Catalog Manager** | Operations staff | Create/edit products & categories, bulk import/export |
| **Viewer** | Sales / support staff | Browse and search catalog, read-only |

---

## 3. Deliverable A — Landing Page

### 3.1 Objectives
- Communicate value proposition within 5 seconds.
- Drive signups (primary CTA: "Start Free").
- Present pricing plans transparently.

### 3.2 Page Structure

| Section | Content |
|---|---|
| Hero | Headline, subheadline, primary CTA ("Start Free"), product screenshot |
| Features | 3–6 feature blocks: Category hierarchy, Product management, CSV import/export, Search & filters, Team roles, Bulk actions |
| How It Works | 3-step visual: Sign up → Build categories → Add products |
| Pricing | Plan comparison table (Free / Starter / Pro) with CTA per plan |
| FAQ | 6–8 common questions |
| Footer | Links: Terms, Privacy, Contact, Login |

### 3.3 Landing Page Requirements

| ID | Requirement | Priority |
|---|---|---|
| LP-01 | Responsive design (mobile, tablet, desktop) | Must |
| LP-02 | Signup and Login CTAs linking to the back-office auth pages | Must |
| LP-03 | Pricing section rendered from the same plan configuration used in billing | Must |
| LP-04 | SEO basics: meta tags, OG tags, sitemap, semantic HTML | Must |
| LP-05 | Page load < 2s, Lighthouse performance ≥ 90 | Must |
| LP-06 | Contact form or mailto link | Should |
| LP-07 | Cookie consent banner (GDPR) | Must |

---

## 4. Deliverable B — Back-Office (Admin Dashboard)

### 4.1 Authentication & Tenancy

| ID | Requirement | Priority |
|---|---|---|
| AUTH-01 | Email/password signup with email verification | Must |
| AUTH-02 | Google OAuth login | Should |
| AUTH-03 | Password reset via email | Must |
| AUTH-04 | Roles: Admin, Manager, Viewer | Must |
| AUTH-05 | Multi-tenant data isolation (all data scoped to organization) | Must |
| AUTH-06 | Team invitations via email with role assignment | Must |
| AUTH-07 | Session management: logout, token expiry | Must |

### 4.2 Category Feature

| ID | Requirement | Priority |
|---|---|---|
| CAT-01 | CRUD operations for categories | Must |
| CAT-02 | Fields: name (required, unique per tenant), slug (auto), description, image, parent category, sort order, status (active/archived) | Must |
| CAT-03 | Hierarchy up to 3 levels deep | Must |
| CAT-04 | Drag-and-drop reordering within a level | Must |
| CAT-05 | Product count displayed per category | Must |
| CAT-06 | Delete protection: prompt to reassign products before deletion | Must |
| CAT-07 | Category tree view + flat list view | Must |

### 4.3 Product Feature

Fixed schema — no custom fields.

| ID | Requirement | Priority |
|---|---|---|
| PRD-01 | CRUD operations for products | Must |
| PRD-02 | Fixed fields: name (required), SKU (unique per tenant), description (rich text), price, compare-at price, cost, images (max 10), categories (multi-select), tags, status (draft/active/archived) | Must |
| PRD-03 | Single currency for all prices (system default: USD) | Must |
| PRD-04 | Full-text search on name, SKU, description | Must |
| PRD-05 | Filters: category, status, price range, tags | Must |
| PRD-06 | Sorting: name, price, created date, updated date | Must |
| PRD-07 | Pagination (25/50/100 per page) | Must |
| PRD-08 | CSV import with column mapping, validation, and downloadable error report | Must |
| PRD-09 | CSV export (filtered or full catalog) | Must |
| PRD-10 | Duplicate product action | Must |
| PRD-11 | Bulk actions: change status, assign category, delete | Must |
| PRD-12 | Activity log per product (who changed what, when) | Must |

### 4.4 Dashboard & Settings

| ID | Requirement | Priority |
|---|---|---|
| DASH-01 | Overview: total products, total categories, products by status, recent activity | Must |
| SET-01 | Organization profile: name, logo | Must |
| SET-02 | User management: invite, change role, deactivate | Must |
| SET-03 | Billing: plan selection, upgrade/downgrade, payment method, invoices (Stripe) | Must |

### 4.5 Subscription Plans

| Plan | Price | Limits |
|---|---|---|
| Free | $0 | 50 products, 10 categories, 1 user |
| Starter | $19/mo | 1,000 products, unlimited categories, 3 users |
| Pro | $49/mo | 10,000 products, unlimited categories, 10 users |

Plan limits enforced in the back-office (block creation past limit with upgrade prompt).

---

## 5. Non-Functional Requirements

| Area | Requirement |
|---|---|
| Performance | Back-office page load < 2s; search results < 500ms up to 10k products |
| Availability | 99.9% uptime target |
| Security | HTTPS everywhere, argon2/bcrypt hashing, OWASP Top 10 compliance, strict tenant isolation |
| Compliance | GDPR-ready: data export & account deletion; cookie consent on landing page |
| Accessibility | WCAG 2.1 AA (landing page and back-office) |
| Browsers | Latest 2 versions of Chrome, Firefox, Safari, Edge |

---

## 6. Data Model (High-Level)

```
Organization (tenant)
 ├── Users (role: admin | manager | viewer)
 ├── Subscription (plan, status, Stripe refs)
 ├── Categories
 │     ├── id, name, slug, description, image_url
 │     ├── parent_id (nullable, max depth 3)
 │     ├── sort_order, status, timestamps
 ├── Products
 │     ├── id, name, sku, description, price, compare_at_price, cost
 │     ├── status (draft | active | archived), tags[]
 │     ├── images[] (max 10), timestamps
 ├── ProductCategory (many-to-many join)
 └── ActivityLog (entity, action, user, diff, timestamp)
```

---

## 7. Key Screens

**Landing Page**
1. Home (hero, features, how it works, pricing, FAQ, footer)

**Back-Office**
2. Auth: Sign up, Login, Forgot password, Accept invite
3. Dashboard: catalog stats + recent activity
4. Product List: table with search, filters, bulk actions
5. Product Create/Edit: form, image uploader, category multi-select, rich text
6. CSV Import Wizard: upload → map columns → validate → confirm → report
7. Category Manager: tree view with drag-and-drop + product counts
8. Team & Settings: users, roles, org profile
9. Billing: plan, payment method, invoices

---

## 8. Suggested Tech Stack

| Layer | Technology |
|---|---|
| Frontend | React (Next.js) — landing page (static/SSG) + back-office (app) |
| Styling | Tailwind CSS |
| Backend | Node.js (NestJS) or Laravel |
| Database | PostgreSQL with row-level tenant isolation |
| Search | PostgreSQL full-text search |
| Storage | S3-compatible object storage for images |
| Auth | JWT + Google OAuth 2.0 |
| Billing | Stripe (subscriptions) |
| Hosting | Vercel (frontend) + managed backend & Postgres |

---

## 9. Success Metrics

| Metric | Target (6 months post-launch) |
|---|---|
| Landing page → signup conversion | ≥ 3% |
| Activation rate (created ≥1 product) | ≥ 60% of signups |
| Free → Paid conversion | ≥ 5% |
| Monthly churn | < 4% |
| CSV import success rate | ≥ 95% |

---

## 10. Release Plan — Single Phase

| Week | Milestone |
|---|---|
| 1–2 | Setup: repo, CI/CD, DB schema, auth & tenancy foundation |
| 3–4 | Category feature (CRUD, hierarchy, tree view, drag & drop) |
| 5–7 | Product feature (CRUD, search, filters, bulk actions, activity log) |
| 8–9 | CSV import/export wizard |
| 10 | Team management, roles, settings |
| 11 | Billing & plan limits (Stripe) |
| 12 | Landing page (design + build + SEO) |
| 13 | QA, security review, tenant-isolation testing, accessibility audit |
| 14 | Launch |

---

## 11. Risks & Mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| CSV imports with dirty data | High support load | Strict validation + downloadable error report |
| Tenant data leakage | Critical | Row-level security + automated isolation tests |
| Scope creep (custom fields, integrations) | Delayed launch | Non-goals locked; change requests deferred post-launch |
| Single-phase timeline slip | Launch delay | Weekly milestone reviews; landing page can be built in parallel |
