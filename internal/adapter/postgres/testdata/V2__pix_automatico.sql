-- Pix Automático: consentimentos recorrentes e cobranças, do ponto de vista da iniciadora.

-- As jornadas de dados e de pagamento usam o mesmo redirect_uri; a sessão diz qual é qual.
alter table authorization_sessions drop constraint authorization_sessions_consent_id_fkey;
alter table authorization_sessions add column purpose varchar(32) not null default 'DATA_SHARING';

create table recurring_consents (
    id                    uuid primary key,
    payer_cpf             varchar(11)   not null,
    institution_id        varchar(64)   not null,
    external_id           varchar(256)  not null unique,
    creditor_name         varchar(140)  not null,
    creditor_cnpj         varchar(14)   not null,
    creditor_ispb         varchar(8)    not null,
    creditor_issuer       varchar(4)    not null,
    creditor_number       varchar(20)   not null,
    creditor_account_type varchar(4)    not null,
    contract_id           varchar(35)   not null,
    description           varchar(140)  not null,
    recurrence_interval   varchar(16)   not null,
    maximum_amount        numeric(16, 2) not null check (maximum_amount > 0),
    first_payment         numeric(16, 2) check (first_payment > 0 and first_payment <= maximum_amount),
    start_date            date          not null,
    end_date              date          not null,
    retry_accepted        boolean       not null,
    status                varchar(32)   not null,
    rejection_reason      varchar(64),
    revoked_by            varchar(16),
    revoked_from          varchar(16),
    revocation_reason     varchar(64),
    created_at            timestamptz   not null,
    status_updated_at     timestamptz   not null,
    constraint ck_rc_status check (status in ('AWAITING_AUTHORISATION', 'AUTHORISED', 'REJECTED', 'REVOKED')),
    constraint ck_rc_rejection check ((status = 'REJECTED') = (rejection_reason is not null)),
    constraint ck_rc_revocation check ((status = 'REVOKED') = (revoked_by is not null))
);

create index ix_rc_payer on recurring_consents (payer_cpf);
create index ix_rc_open on recurring_consents (status) where status in ('AWAITING_AUTHORISATION', 'AUTHORISED');

create table recurring_consent_transitions (
    consent_id  uuid        not null references recurring_consents (id) on delete cascade,
    sequence    int         not null,
    event       varchar(40) not null,
    from_status varchar(32),
    to_status   varchar(32) not null,
    detail      varchar(140),
    occurred_at timestamptz not null,
    primary key (consent_id, sequence)
);

create table recurring_payments (
    id                  uuid primary key,
    consent_id          uuid           not null references recurring_consents (id) on delete cascade,
    kind                varchar(16)    not null,
    amount              numeric(16, 2) not null check (amount > 0),
    payment_date        date           not null,
    reference           varchar(16)    not null,
    end_to_end_id       varchar(32)    not null unique,
    -- A mesma cobrança sempre sai com a mesma chave: reenviar nunca duplica.
    idempotency_key     varchar(128)   not null,
    external_id         varchar(256) unique,
    status              varchar(8),
    rejection_reason    varchar(64),
    original_payment_id uuid references recurring_payments (id),
    attempt             int            not null,
    created_at          timestamptz    not null,
    constraint uq_payment_idempotency unique (consent_id, idempotency_key),
    constraint ck_payment_kind check (kind in ('FIRST_PAYMENT', 'SCHEDULED', 'RETRY')),
    constraint ck_payment_retry check ((kind = 'RETRY') = (original_payment_id is not null))
);

create index ix_payments_open on recurring_payments (created_at) where status is null or status not in ('ACSC', 'RJCT', 'CANC');

create table recurring_payment_transitions (
    payment_id  uuid        not null references recurring_payments (id) on delete cascade,
    sequence    int         not null,
    from_status varchar(8),
    to_status   varchar(8)  not null,
    reason      varchar(64),
    occurred_at timestamptz not null,
    primary key (payment_id, sequence)
);
