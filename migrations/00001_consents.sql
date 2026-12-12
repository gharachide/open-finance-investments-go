-- +goose Up
-- Mesmo esquema do projeto Kotlin (Flyway V1 + a parte de V2 que toca authorization_sessions).
-- "if not exists" permite que o serviço Go adote um banco já criado pelo Kotlin durante a migração
-- (strangler fig: os dois serviços leem as mesmas tabelas até o corte).

create table if not exists consents (
    id                uuid primary key,
    owner_cpf         varchar(11)  not null,
    institution_id    varchar(64)  not null,
    external_id       varchar(256) not null,
    permissions       text         not null,
    status            varchar(32)  not null,
    rejection_reason  varchar(64),
    rejected_by       varchar(16),
    created_at        timestamptz  not null,
    status_updated_at timestamptz  not null,
    expires_at        timestamptz  not null,
    constraint uq_consents_external unique (institution_id, external_id),
    constraint ck_consents_status check (status in ('AWAITING_AUTHORISATION', 'AUTHORISED', 'REJECTED')),
    constraint ck_consents_rejection check ((status = 'REJECTED') = (rejection_reason is not null))
);

create index if not exists ix_consents_owner on consents (owner_cpf);
create index if not exists ix_consents_open on consents (status, expires_at) where status <> 'REJECTED';

-- Histórico imutável de transições (trilha de auditoria): só insert, nunca update.
create table if not exists consent_transitions (
    consent_id       uuid        not null references consents (id) on delete cascade,
    sequence         int         not null,
    event            varchar(40) not null,
    from_status      varchar(32),
    to_status        varchar(32) not null,
    rejection_reason varchar(64),
    rejected_by      varchar(16),
    expires_at       timestamptz,
    occurred_at      timestamptz not null,
    primary key (consent_id, sequence)
);

-- Jornadas de autorização em andamento. O "state" só pode ser consumido uma vez.
-- Sem FK para consents: o Kotlin também guarda aqui jornadas de Pix Automático (purpose).
create table if not exists authorization_sessions (
    state          varchar(128) primary key,
    nonce          varchar(128) not null,
    code_verifier  varchar(128) not null,
    consent_id     uuid         not null,
    institution_id varchar(64)  not null,
    created_at     timestamptz  not null
);
alter table authorization_sessions add column if not exists purpose varchar(32) not null default 'DATA_SHARING';
create index if not exists ix_authorization_sessions_created on authorization_sessions (created_at);

-- Tokens emitidos pelas transmissoras, cifrados com AES-256-GCM (mesmo formato do TokenCipher.kt).
create table if not exists consent_tokens (
    consent_id              uuid primary key references consents (id) on delete cascade,
    access_token_encrypted  text        not null,
    refresh_token_encrypted text,
    expires_at              timestamptz not null,
    scope                   text        not null,
    updated_at              timestamptz not null default now()
);

-- +goose Down
-- Sem down de propósito: tabelas de auditoria não se apagam por migração.
