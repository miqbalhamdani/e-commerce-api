# User Flow Document
## SaaS Product & Category Management — Back-Office + Landing Page

**Version:** 1.0
**Date:** August 11, 2026
**Related:** PRD v2.0, TDD v1.0, API Spec v1.0

---

## 1. Flow Map (Overview)

```
Landing Page ──► Sign Up ──► Verify Email ──► Onboarding ──► Dashboard
                    │                                            │
                    └──► Log In ─────────────────────────────────┤
                                                                 │
        ┌───────────────┬───────────────┬─────────────┬─────────┴──────┐
        ▼               ▼               ▼             ▼                ▼
   Categories       Products       CSV Import     Team &           Billing
   (tree mgmt)    (list/detail)     /Export      Settings        (plan mgmt)
```

Roles: **Admin** (all flows) · **Manager** (catalog + import/export) · **Viewer** (browse/search/export only).

---

## 2. Flow 1 — Visitor → Signup (Landing Page)

```
[Landing Page]
   │ clicks "Start Free" (hero or pricing card)
   ▼
[Signup Form] full name, email, password, organization name
   │ submit
   ├─ error: email taken ──► inline error, link to Login
   ▼
[Check Your Email screen]
   │ clicks verification link (24h validity)
   ├─ expired ──► "Link expired" page → resend button
   ▼
[Email Verified] → auto-login
   ▼
[Onboarding — 2 steps, skippable]
   Step 1: "Create your first category" (inline mini-form)
   Step 2: "Add your first product or import a CSV" (two buttons)
   ▼
[Dashboard]
```

**Alternative:** "Continue with Google" → OAuth consent → if new user, prompt only for organization name → Dashboard (email pre-verified).

**Edge cases**
- Signup with an email that has a pending invitation → after verification, show "Join Acme Inc?" accept screen instead of creating a new org.
- Password rules unmet → inline validation before submit.

---

## 3. Flow 2 — Login & Recovery

```
[Login] email + password ──► success ──► [Dashboard]
   │                          │
   │                          └─ unverified email ──► resend verification screen
   ├─ "Continue with Google" ──► OAuth ──► [Dashboard]
   └─ "Forgot password?"
         ▼
      [Enter email] → generic "If that account exists, we sent a link"
         ▼
      [Email link, 1h validity] → [Set new password] → all sessions revoked → [Login]
```

Rate limit: 10 attempts/min → show cooldown message (429).

---

## 4. Flow 3 — Category Management (Manager/Admin)

### 4.1 Create category
```
[Category Manager — tree view]
   │ click "+ New Category" (root) or "+" on a node (child)
   ▼
[Side panel form] name*, description, image, parent (pre-filled)
   │ save
   ├─ name duplicate ──► inline error
   ├─ would exceed 3 levels ──► parent selector disables level-3 nodes
   ├─ plan limit reached (Free >10) ──► upgrade modal → [Billing]
   ▼
Tree updates in place, new node highlighted
```

### 4.2 Reorder
```
Drag node within its siblings ──► drop ──► optimistic reorder
   └─ API failure ──► revert + toast "Couldn't save order"
```
(Dragging across parents is out of scope; move is done via Edit → change parent.)

### 4.3 Delete category
```
Click "Delete" on node
   ├─ has child categories ──► blocked modal: "Move or delete subcategories first"
   ├─ has products (e.g. 24)
   │     ▼
   │  [Modal] "This category contains 24 products"
   │     ├─ option A: reassign to → category picker → confirm
   │     └─ option B: remove category from products (detach) → confirm
   └─ empty ──► confirm dialog → deleted, toast with node name
```

---

## 5. Flow 4 — Product Management

### 5.1 Browse & search (all roles)
```
[Product List]
   ├─ type in search box (debounced 300ms) ──► results update
   ├─ filters: category, status, price range, tags (chips shown; clearable)
   ├─ sort by column header
   ├─ pagination 25/50/100
   └─ empty states:
        • no products yet ──► CTA "Add product" + "Import CSV"
        • no results ──► "No matches — clear filters?"
```

### 5.2 Create product (Manager/Admin)
```
[Product List] → "+ New Product"
   ▼
[Product Form]
   name*, SKU*, rich-text description, price, compare-at, cost,
   status (default Draft), tags, categories (multi-select tree),
   images (drag-drop upload, max 10, 5MB each)
   │ save
   ├─ SKU exists ──► inline error with link to the existing product
   ├─ plan limit reached ──► upgrade modal
   ▼
[Product Detail] toast "Product created" · Activity tab shows "created"
```

Image upload sub-flow: drop file → presigned URL fetched → direct S3 upload with progress bar → thumbnail appears (placeholder until worker finishes).

### 5.3 Edit / duplicate / delete
```
Edit ──► same form, Save ──► activity log records field diffs
Duplicate ──► confirm ──► new Draft "name (copy)", SKU "-copy" ──► opens editor
Delete ──► confirm dialog (name typed? no — single confirm) ──► removed, toast
```

### 5.4 Bulk actions (Manager/Admin)
```
Select rows via checkboxes (or "select all matching filter", max 500)
   ▼
Bulk bar appears: [Set status ▾] [Assign category ▾] [Remove category ▾] [Delete]
   │ choose action → confirm modal with count
   ▼
Progress → result toast "42 updated, 0 failed"
   └─ partial failure ──► expandable list of failed items + reasons
```

---

## 6. Flow 5 — CSV Import (Manager/Admin)

```
[Product List] → "Import CSV"
   ▼
Step 1: UPLOAD
   drag/drop .csv (max 25MB / 50k rows) ──► client-side header preview
   ▼
Step 2: MAP COLUMNS
   auto-suggested mapping (Name→name, SKU→sku, …)
   required: name, sku · unmapped columns marked "ignored"
   options: ☑ update existing by SKU · ☐ create missing categories
   ▼
Step 3: VALIDATE (dry-run of first 100 rows)
   preview table with per-row status; errors highlighted
   ├─ >0 blocking config errors ──► back to mapping
   ▼
Step 4: CONFIRM
   summary: "5,000 rows · ~4,950 will import · plan quota after: 5,342/10,000"
   ├─ would exceed plan quota ──► warning + upgrade link (import blocked)
   │ click "Start Import"
   ▼
Step 5: PROGRESS (async job)
   progress bar (polling every 2s) · user may leave; banner persists in list view
   ▼
RESULT
   ├─ completed ──► "5,000 imported ✅"
   ├─ completed_with_errors ──► "4,950 imported, 50 failed" + [Download error report]
   └─ failed ──► error message + retry
```

**Export flow:** Product List → "Export CSV" → uses current filters → toast "Preparing…" → notification with download link (1h expiry).

---

## 7. Flow 6 — Team Management (Admin)

```
[Settings → Team]
   │ "Invite member" → email + role (Admin/Manager/Viewer)
   ├─ plan user limit reached ──► upgrade modal
   ▼
Invitation sent (7-day expiry) · appears in "Pending" list [Resend] [Revoke]

Invitee:
   email link → [Accept Invite]
      ├─ has account ──► login → joined → Dashboard
      └─ no account ──► signup (org pre-linked, no org-name step) → verify → Dashboard

Role change: member row → role dropdown → confirm ──► effective immediately
Remove member: confirm modal ──► sessions revoked
Guard: cannot remove/demote the last Admin (action disabled + tooltip)
```

---

## 8. Flow 7 — Billing (Admin)

```
[Settings → Billing]
   shows: plan, status, renewal date, usage bars (products/categories/users)
   │
   ├─ "Upgrade" ──► plan picker ──► Stripe Checkout ──► success URL
   │       ▼
   │   webhook updates plan ──► Billing page shows new plan + limits
   │
   ├─ "Manage payment & invoices" ──► Stripe Customer Portal
   │
   └─ Downgrade ──► if current usage exceeds target plan limits:
           blocking modal "You have 1,240 products; Starter allows 1,000.
           Archive/delete to proceed." else → portal downgrade

Payment failure path:
   past_due banner (all pages, Admin sees CTA) → 7 days grace →
   org becomes read-only for creation → resolved via portal → restored
```

**Plan-limit interception (any flow):** any create action over quota → 402 → consistent upgrade modal: current usage, limit, [View plans].

---

## 9. Flow 8 — Dashboard (all roles)

```
[Dashboard]
   stat cards: Total products · Total categories · By status (draft/active/archived)
   recent activity feed (last 20, org-wide) → click item → entity detail
   quick actions: + Product · + Category · Import CSV   (hidden for Viewer)
```

---

## 10. Viewer Experience (read-only)

- All create/edit/delete/import controls hidden (not merely disabled).
- Can: browse, search, filter, view product detail & activity, export CSV.
- Direct API attempts return 403; UI shows "You need Manager access" toast if ever triggered.

---

## 11. Global States & Errors

| Situation | UX |
|---|---|
| Session expired | Redirect to login with "Session expired" notice; return-to URL preserved |
| Offline / network error | Toast + retry button; forms preserve input |
| 402 plan limit | Standard upgrade modal (single component everywhere) |
| 403 role | "Insufficient permission" toast |
| 404 (wrong tenant / deleted) | Friendly not-found page within app shell |
| Long lists loading | Skeleton rows |
| Destructive actions | Always confirm-modal, never single-click |
