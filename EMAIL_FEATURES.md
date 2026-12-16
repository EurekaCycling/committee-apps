# Email Features

## Goals
- Club role addresses (president@, treasurer@, secretary@, info@eurekacycling.org.au)
  belong to the club, not a person.
- Mail is forwarded to the current holder's personal email and archived in a
  secure web inbox in the committee app.
- Holders can reply as the role address from the web app, Gmail or a desktop
  mail client (SMTP send-as).
- Sent and received mail is stored, so the next holder sees both sides of every
  conversation.
- Handover is one change in the app: the new holder gets the full history, the
  old holder stops receiving mail and their sending credentials are revoked.
- Low cost: serverless only (SES, S3, Lambda), cents per month at club volume.

## Out of Scope
- IMAP and POP access. Lambda cannot accept inbound TCP connections, and an
  always-on mail server is not worth the cost or upkeep. Desktop clients use
  forwarding plus SMTP send-as instead.
- Amazon WorkMail (end of support 31 March 2027, closed to new customers).

## Roles
- Holder: assigned to one or more mailboxes; reads, replies and manages spam
  for those mailboxes.
- Admin: creates mailboxes, assigns holders, issues and revokes SMTP
  credentials, sees the unrouted catch-all. New `admin` value for Cognito
  `custom:role`; admins also get committee access (not treasurer-only pages).
- Mailboxes (including `info@`) are readable only by their named holders, not
  by every committee member.

## Prerequisite: Server-side Authorisation (done, phase 1)
- Backend handlers trusted any valid Cognito token and never checked
  `custom:role`, while the user pool allows self sign-up. Role checks existed
  only in the frontend (`ProtectedRoute`, `Navigation`).
- `backend/internal/endpoints/authz.go` reads the Cognito claims (`sub`,
  `email`, `custom:role`) and defines the role groups.
- Every entry in the `routes` map in `backend/cmd/api/main.go` lists its roles;
  `handleRequest` returns 403 before dispatch. It fails closed: no claims, no
  role or an empty role list is denied.
- Mail endpoints (phase 4+) will additionally check the caller is a holder of
  the requested mailbox.

## Architecture
```
Inbound
Sender --MX--> SES receipt rule (*@eurekacycling.org.au, spam/virus scan, TLS required)
                 |- S3 action     -> MailBucket/raw/{messageId}
                 '- Lambda action -> mail-in function (async)
                                      |- parse MIME, apply spam rules
                                      |- route to mailbox (or unrouted)
                                      |- store message + thread metadata
                                      '- forward to holders (SES SendRawEmail)

Outbound from Gmail / desktop client
Client --SMTP AUTH:587--> SES Mail Manager authenticated ingress endpoint (per mailbox)
                            '- rule set (per mailbox): drop unless From contains mailbox address
                                 |- Write to S3 -> MailBucket/sent-raw/{address}/ -> S3 event -> mail-in function (direction=out)
                                 '- Send to Internet (SES, domain DKIM)

Web app
/mail --API Gateway + Cognito--> API Lambda
          list threads, read, attachments (presigned), reply/compose, admin
```

## Infrastructure (CDK)
- Mail resources live in their own stack, `CommitteeAppsMailProd`
  (`cdk/lib/committee-mail-stack.ts`, wired in `cdk/bin/cdk.ts`). It imports
  the DataBucket from `CommitteeAppsBackendProd`, so it deploys after it. Only
  one mail stack per account/region, because SES has one active receipt rule
  set. There is no mail stack for the Test environment.
- Region: both stacks are deployed in ap-southeast-2 (SES receiving and Mail
  Manager are both available there). The stack env is not pinned in code; the
  deploy region decides.
- SES domain identity for eurekacycling.org.au:
  - Easy DKIM (3 CNAMEs).
  - Custom MAIL FROM `bounce.eurekacycling.org.au` (MX + SPF TXT).
  - DMARC TXT, starting at `p=none`, tightening to `quarantine` once clean.
- MX record for the domain -> `inbound-smtp.ap-southeast-2.amazonaws.com`.
  As of 2026-10-26 the domain's MX is `inbound-smtp.us-east-1.amazonaws.com`,
  but account 753675398257 has no SES receipt rules or identities in us-east-1
  or ap-southeast-2. Either another AWS account handles it or the record is
  stale (see Open Questions).
- DNS is hosted in Cloudflare and managed manually (not by CDK). The stack
  outputs the records to create (DKIM tokens from `ses.EmailIdentity`, MAIL
  FROM MX/SPF, inbound MX, DMARC). In Cloudflare:
  - DKIM CNAMEs must be "DNS only" (grey cloud); proxied CNAMEs break DKIM.
  - Disable Cloudflare Email Routing for the zone if enabled; it owns the MX
    records and conflicts with SES.
  - Records are verified when SES shows the identity and MAIL FROM as verified.
- Request SES production access in ap-southeast-2 (the account is in the
  sandbox: 200/day, verified recipients only, which blocks forwarding).
- Receipt rule set: one domain-wide rule, scanning on, TLS required, activated
  by a custom resource (CloudFormation cannot activate rule sets). No rule sets
  existed in the account on 2026-10-26.
- `MailBucket`: RETAIN, versioned, SSE, enforceSSL, block public access.
  - The SES S3 action adds the bucket policy for `ses.amazonaws.com`.
  - Lifecycle: everything expires after 7 years; `raw/`, `sent-raw/` and
    `attachments/` move to Glacier Instant Retrieval after 90 days; objects
    tagged `status=spam` or `status=quarantine` expire after 30 days;
    noncurrent versions expire after 30 days.
  - S3 notification on `sent-raw/` -> mail-in function.
- `MailInFunction`: Go Lambda from the same module (`backend/cmd/mailin/main.go`),
  S3 read/write on MailBucket, read on DataBucket, `ses:SendRawEmail` on the
  domain identity and configuration set.
- API Lambda (phase 4+): `MAIL_BUCKET_NAME` env var, MailBucket read/write,
  `ses:SendRawEmail` on the domain identity. The backend stack must not take
  a reference to the mail stack (that would be a cross-stack cycle): give
  MailBucket a fixed name, or have the mail stack grant the API Lambda's role.
- SES configuration set with bounce/complaint/reject events to SNS -> mail-in
  function, which stores them under `events/` for the admin UI.
- SES Mail Manager shared parts in CDK: traffic policy (deny unless TLS 1.2+)
  and the IAM role the rule sets use (`s3:PutObject` on `sent-raw/*`,
  `ses:SendRawEmail`). Per-mailbox ingress points and rule sets are created by
  `backend/tools/mailadmin`, because the SMTP password must not live in the
  CloudFormation template. Mail Manager archiving is not used (the S3 copy
  replaces it).

## Data
### Mailbox config (DataBucket `mail/mailboxes.json`)
```json
[{
  "address": "treasurer@eurekacycling.org.au",
  "displayName": "Eureka Cycling Treasurer",
  "aliases": ["finance@eurekacycling.org.au"],
  "holders": [{ "sub": "...", "email": "jo@example.com", "forward": true }],
  "ingressPointId": "inp-...",
  "ruleSetId": "rs-...",
  "allowlist": ["bank.com.au"],
  "blocklist": ["spammer@example.com"]
}]
```
- The club's role mailboxes are kept locally in `infra/mail/mailboxes.json`,
  which is git-ignored because it holds personal emails (the repo is public).
  The live copy is in the data bucket; fetch it with `mailadmin config-get`.
  Mailboxes: president, secretary, treasurer, committee, marshalling,
  handicapper. Apply with
  `go run ./tools/mailadmin config-put ../infra/mail/mailboxes.json` from
  `backend/`. `TestStaticMailboxesValid` runs the same validation when the
  file exists.
- `ingressPointId` and `ruleSetId` are managed by `mailadmin smtp-setup` /
  `smtp-remove`; `config-put` keeps them.
- Addresses and aliases must be stored lowercase and are matched
  case-insensitively. `mailadmin config-put` validates the file (domain,
  duplicates, no forwarding into the club domain).
- Mail to unknown addresses goes to an `unrouted` mailbox visible to admins.
  Never bounce (avoids backscatter).
- Every change writes an audit record to `mail/history/{timestamp}.json`
  (who, what, when).

### Messages (MailBucket)
- `raw/{sesMessageId}`, `sent-raw/{address}/{key}`: original MIME as
  received/sent.
- `mailboxes/{address}/msgs/{invertedTs}_{id}.json`: one object per message,
  newest first via prefix listing. No shared index, so concurrent Lambdas never
  contend. `id` is a hash of the Message-ID.
  - from, to, cc, subject, date, receivedAt, size, messageId, threadId
  - direction: `in` | `out`
  - status: `inbox` | `spam` | `quarantine`
  - verdicts: spam, virus, spf, dkim, dmarc, dmarcPolicy
  - attachments: name, type, size, key (`attachments/{address}/{id}/{nn}-{name}`;
    not extracted for quarantined mail)
  - rawKey, fromMismatch (sent mail whose From is not the mailbox)
- `mailboxes/{address}/threads/{threadId}.json`: subject, participants, last
  activity, message keys and the current index key. Updated with S3
  conditional writes (`If-Match` / `If-None-Match`) and retried on conflict.
- `mailboxes/{address}/thread-index/{invertedLastTs}_{threadId}`: empty marker
  for listing threads newest first; replaced when a thread gets new mail.
  Readers must check it against the thread's `indexKey` (a crash can leave a
  stale marker).
- threadId = hash of the root Message-ID from `References`, else
  `In-Reply-To`, else the message's own Message-ID.
- Only inbox mail joins threads. Spam and quarantine stay in `msgs/` only;
  "Not spam" (phase 5) adds them to their thread.
- `mailboxes/{address}/ids/{id}`: written last, after storing and forwarding.
  Its presence means the message is fully processed, so Lambda retries never
  duplicate and the same Message-ID is stored once per mailbox.
- `events/{yyyy-mm}/...`: SES bounce/complaint/reject events for forwards.
- `mailboxes/unrouted/...`: mail for addresses with no mailbox.

## Inbound Processing (mail-in function)
| Condition | Action |
|---|---|
| virusVerdict = FAIL | Quarantine: store, never forward, attachments blocked |
| Sender on mailbox allowlist | Inbox (overrides spam, never virus) |
| dmarcVerdict = FAIL and sender policy = reject or quarantine | Spam (anti-spoofing) |
| spamVerdict = FAIL | Spam |
| Sender on mailbox blocklist | Spam |
| Otherwise | Inbox + forward |

## Forwarding
- Only inbox mail is forwarded; spam and quarantine are never forwarded
  (protects the club domain and SES reputation).
- Rewrite for DMARC: `From: "Original Name via Eureka Cycling Treasurer"
  <forwarder@eurekacycling.org.au>`, `Reply-To:` the original Reply-To or
  From. The From uses `forwarder@`, not the role address: once a holder adds
  the role address as a Gmail send-as identity, Gmail would show forwards from
  it as sent by "me". Original `To`/`Cc` headers are kept so clients
  auto-select the role address when replying; only the envelope recipient
  changes (SES v1 `SendRawEmail` with explicit destinations).
- DKIM-Signature, ARC-*, Sender and Return-Path are removed; the original body
  and its Content-* headers are wrapped unchanged as the first part of a
  `multipart/mixed` (SES limit 40 MB).
- Footer part with a link to the message in the web inbox, noting that replies
  from a personal address expose that address.
- Loop guard: never forward to an @eurekacycling.org.au address; add
  `X-Eureka-Forwarded` and drop any message that already has it.

## Sending
### Web app
- Reply and compose as the role address. Raw MIME built with `In-Reply-To` and
  `References`, sent via SES, stored with direction `out`.

### Gmail and desktop clients (SMTP send-as)
- Holder adds the role address as a sending identity:
  - Gmail: Settings -> Accounts -> Send mail as; untick "Treat as an alias";
    optionally "Reply from the same address the message was sent to".
  - Outlook desktop, Apple Mail, Thunderbird: extra SMTP identity.
- Server: the mailbox's Mail Manager authenticated ingress endpoint (its
  `ARecord` host), port 587, STARTTLS. Username is the ingress point id
  (`inp-...`); one password per mailbox, shared by its holders.
- Gmail's verification code is sent to the role address and arrives via
  forwarding.
- The rule set drops mail unless `From` contains the mailbox address, so a
  holder cannot send as another role. The mail-in function also flags
  `fromMismatch` if anything slips through.
- All sent mail is captured to `sent-raw/{address}/` and threaded like inbound
  mail. If the archive write fails, the mail is still sent.
- Until the admin UI exists (phase 4), `backend/tools/mailadmin` runs these
  steps: `smtp-setup`, `smtp-rotate`, `smtp-remove`, `config-get`,
  `config-put`.

### Handover
- Admin assigns the new holder in the admin screen (phase 4; until then
  `mailadmin config-put` then `mailadmin smtp-rotate`). The app:
  - Updates holders and forwarding in `mailboxes.json`, writes an audit record
    to `mail/history/`.
  - Rotates the mailbox's SMTP password (old holder's client stops sending).
  - Shows the new credential to the new holder once.
- Copies already forwarded to the old holder's personal mailbox remain there;
  the club's record is the web inbox.

## Backend API (`backend/internal/endpoints/mail.go`)
| Route | Purpose | Access |
|---|---|---|
| GET /mail/mailboxes | Mailboxes the caller holds | holder |
| GET /mail/threads?mailbox=&status=&before= | Paged thread list | holder |
| GET /mail/thread?mailbox=&id= | All messages in a thread | holder |
| GET /mail/message?mailbox=&id= | Metadata + sanitised HTML/text | holder |
| GET /mail/attachment?mailbox=&id=&name= | Presigned S3 URL (5 min) | holder |
| POST /mail/send | Reply or compose as role address | holder |
| POST /mail/message/status | Spam / not spam / restore; updates lists | holder |
| GET /mail/admin/mailboxes | All mailboxes + unrouted | admin |
| POST /mail/admin/mailboxes | Create mailbox, assign holders, toggle forward | admin |
| POST /mail/admin/smtp/rotate | Issue new SMTP credential | admin |

- MIME parsing: phases 2-3 only need headers and attachments, which the
  standard library handles (`net/mail`, `mime/multipart`). Rendering bodies
  (charsets, malformed mail) in phase 5 needs `github.com/jhillyerd/enmime`;
  note its v2.5 pulls in about 20 modules and requires Go 1.25.
- HTML sanitising: `github.com/microcosm-cc/bluemonday` server side.

## Frontend
- `/mail`: mailbox switcher, thread list (Inbox / Spam / Quarantine), thread
  view showing both directions in order, reply and compose.
- HTML rendered in `<iframe sandbox>` with no scripts; remote images blocked
  by default with a "show images" toggle.
- Spam / Not spam actions on each message.
- `/mail/admin`: mailboxes, holders, forwarding, SMTP credential rotation,
  audit history, unrouted mail.
- Navigation link for holders and admins; mocks in `src/mocks/` for
  `VITE_NO_AUTH`.

## Phases
1. Done (code): server-side authorisation for all routes; `admin` role.
2. Done (code): infra + forward-only MVP: SES identity, receipt rule,
   MailBucket, mail-in function with spam rules, threading metadata and
   forwarding; `mailboxes.json` managed with `mailadmin config-put`. Needs
   deploy, DNS and SES production access.
3. Done (code): SMTP send-as with sent-mail capture (traffic policy and role in
   CDK, per-mailbox endpoints via `mailadmin`). Spike items still to verify on
   the deployed stack (see Risks).
4. Admin UI: mailboxes, holders, handover, credential rotation, audit.
5. Web inbox: threads, read, attachments, spam actions.
6. Web reply and compose.

## Cost (approx., USD, check current SES pricing)
- SES receiving: $0.10 / 1,000 emails + $0.09 / 1,000 incoming 256 KB chunks.
- SES sending/forwarding: $0.10 / 1,000.
- Mail Manager processing: $0.15 / 1,000 emails; authenticated ingress
  endpoints are complimentary (open endpoints are $50/month and not used).
- S3 and Lambda: within free tier or cents.
- Expected total at a few hundred emails per month: well under $1.

## Risks / Spike
- Mail Manager, confirmed: available in ap-southeast-2; authenticated ingress
  points take one SMTP password (8-64 chars) or a Secrets Manager secret;
  username is the ingress point id; `UpdateIngressPoint` rotates the password.
- Mail Manager, still to verify on the deployed stack:
  - Authenticated ingress points are free (pricing page lists only open/mTLS
    at $50/month).
  - Gmail and desktop clients accept the endpoint on 587.
  - The traffic policy (`DENY` by default, `ALLOW` when TLS is at least 1.2)
    lets clients through.
  - The `FROM CONTAINS address` rule condition is case-insensitive (holders
    should use the lowercase address until confirmed).
  - The S3 key layout Mail Manager writes under `sent-raw/{address}/`.
- Fallback if Mail Manager fails the spike: plain SES SMTP with one IAM user per
  mailbox (`/mail-smtp/{mailbox}`, `ses:SendRawEmail` with condition
  `ses:FromAddress`), rotated at handover. Mail sent from clients is then not
  archived; only web-app sent mail is stored.
- SES spam verdicts are coarse; some spam will reach `info@`. Use a website
  contact form instead of publishing `info@`. Mail Manager filter add-ons need
  an open endpoint ($50/month) - only if spam becomes a real problem.

## Decisions
- Mailbox administration: new `admin` role.
- `info@` and all other mailboxes: named holders only.
- Retention: 7 years.
- The club does not qualify for Google Workspace or Microsoft 365 nonprofit.
- DNS stays in Cloudflare, managed manually from the stack outputs.

## Open Questions
- The current MX points at SES in us-east-1, but not in this account. Send a
  test email to info@: a 550 bounce means the record is stale; delivery means
  another account handles the domain and its addresses must move into
  `mailboxes.json` before switching MX.

## Rollout
1. Deploy the stack; collect the `MailDns*` outputs.
2. In Cloudflare add the DKIM CNAMEs (DNS only), MAIL FROM MX and SPF, and
   DMARC. Do not change the root MX yet. Optionally add a root SPF
   `v=spf1 include:amazonses.com ~all` if nothing else sends as the domain.
3. Wait for SES to show the identity and MAIL FROM as verified; request SES
   production access in ap-southeast-2.
4. Create `mailboxes.json` and upload it with `mailadmin config-put`.
5. Switch the root MX to the `MailDnsInboundMx` output; send test mail to each
   address and check forwarding.
6. For each mailbox, `mailadmin smtp-setup ADDRESS` and give the holder the
   credentials; test Gmail send-as and check the sent copy is captured.
