<div align="center">

<p>
  <img src="web-app/src/assets/RealLive-logo.svg" alt="RealLive" width="280" />
</p>

**Distributed Live Streaming Platform**

<p>
  <img src="https://img.shields.io/badge/Spring_Boot-4.1.1-6DB33F?logo=springboot" alt="Spring Boot 4.1.1" />
  <img src="https://img.shields.io/badge/Java-21-ED8B00?logo=openjdk&logoColor=white" alt="Java 21" />
  <img src="https://img.shields.io/badge/NestJS-12-E0234E?logo=nestjs" alt="NestJS 12" />
  <img src="https://img.shields.io/badge/PostgreSQL-17-336791?logo=postgresql" alt="PostgreSQL 17" />
  <img src="https://img.shields.io/badge/MongoDB-8.0-47A248?logo=mongodb" alt="MongoDB 8.0" />
  <img src="https://img.shields.io/badge/Redis-7.4-DC382D?logo=redis" alt="Redis 7.4" />
  <img src="https://img.shields.io/badge/Kafka-4.2-231F20?logo=apachekafka&logoColor=white" alt="Apache Kafka 4.2" />
</p>
<p>
  <img src="https://img.shields.io/badge/Docker-Compose-2496ED?logo=docker" alt="Docker Compose" />
  <img src="https://img.shields.io/badge/Cloudflare_R2-S3-F38020?logo=cloudflare" alt="Cloudflare R2" />
  <img src="https://img.shields.io/badge/React-19-149ECA?logo=react" alt="React 19" />
  <img src="https://img.shields.io/badge/TypeScript-6.0-3178C6?logo=typescript" alt="TypeScript 6.0" />
  <img src="https://img.shields.io/badge/Vite-8.3-7C3AED?logo=vite" alt="Vite 8.3" />
  <img src="https://img.shields.io/badge/Tailwind_CSS-v4-38B2AC?logo=tailwindcss" alt="Tailwind CSS v4" />
  <img src="https://img.shields.io/badge/Kotlin-2.2-7F52FF?logo=kotlin" alt="Kotlin 2.2" />
</p>

</div>

---

## Overview

**RealLive** is a live streaming platform where creators broadcast directly from OBS Studio and connect with audiences in real time. Viewers can watch live channels, interact through live chat, and support streamers with in-platform donations and virtual gifts.

---

## System Architecture

<p align="center">
  <img src="docs/architecture/image/Architecture%20Design.png" alt="RealLive System Architecture" width="760" />
</p>

---

## Key Features

| Feature | Description |
| :--- | :--- |
| **Live Streaming** | Broadcast live from OBS Studio over RTMP and stream HLS through a self-hosted OpenResty edge with JWT/JWKS auth and automated thumbnails. |
| **Donations & Virtual Gifts** | Top up coins via VNPay and send virtual gifts directly to streamers during live broadcasts with idempotent transaction and revenue tracking. |
| **Real-Time Live Chat** | Communicate in real time with streamers and viewers in per-session WebSocket chat rooms with cursor-paginated history. |
| **Concurrent Viewer Tracking (CCV)** | Track real-time concurrent viewer counts via batched heartbeat aggregation from the HLS edge. |
| **Personalized Channel Discovery** | Discover and recommend channels tailored to viewer interests and categories. |
| **Live Stream Moderation** | Empower streamers and channel moderators to ban disruptive viewers and enforce channel rules in real time during live broadcasts. |

---

## Service Decomposition

| Module | Local Port | Stack | Responsibility | Status |
| :--- | :---: | :--- | :--- | :---: |
| [api-gateway](api-gateway/README.md) | `8888` | Java 21, Spring Cloud Gateway, Redis | Single API entry point, JWT auth, CORS, routing & rate limiting | Implemented |
| [user-service](user-service/README.md) | `8080` | Java 21, Spring Boot, PostgreSQL, Redis, Kafka, R2 | Identity, auth (JWT/OAuth2), profiles, roles, streamer onboarding | Implemented |
| [channel-service](channel-service/README.md) | `8081` | Java 21, Spring Boot, PostgreSQL, Redis, R2 | Channel profiles, categories, followers, channel moderators | Implemented |
| [stream-service](stream-service/README.md) | `8082` | Java 21, Spring Boot, PostgreSQL, Redis, Kafka | Stream sessions, stream keys, JWKS auth, CCU tracking, thumbnail orchestration | Implemented |
| [payment-service](payment-service/README.md) | `8083` | Java 21, Spring Boot, PostgreSQL, Redis, VNPay | Coin wallets, deposits, virtual gifts, donations & streamer revenue | Implemented |
| [notification-service](notification-service/README.md) | `8085` | Java 21, Spring Boot, PostgreSQL, Redis, Kafka, SendGrid | Event-driven email & user notification delivery with retry tracking | Implemented |
| [chat-service](chat-service/README.md) | `3001` | Node.js, NestJS, Socket.IO, MongoDB, Redis | Authenticated realtime livestream chat & cursor-paginated history | Implemented |
| [media-server](media-server/README.md) | `1935` / `9997` | MediaMTX, Docker, Python hooks | RTMP ingest, HLS origin, JWKS auth & Kafka lifecycle webhooks | Implemented |
| [media-edge](media-edge/README.md) | `8898` | OpenResty (Nginx + LuaJIT) | Self-hosted HLS edge cache, stateless RS256/JWKS verifier & CCU collector | Implemented |
| [media-worker](media-worker/README.md) | `8090` | Node.js, NestJS, BullMQ, FFmpeg, R2 | Queued HLS frame extraction & thumbnail upload worker | Implemented |
| [web-app](web-app/README.md) | `5173` | React 19, TypeScript, Vite, Tailwind CSS, `hls.js` | Browser UI for viewers, streamers, moderators & admins | Implemented |
| [vod-service](vod-service/) | `8084` | Java 21, Spring Boot, PostgreSQL, Kafka | Recorded livestream metadata & VOD publishing | Scaffold |
| [mobile-app](mobile-app/) | — | Kotlin, Jetpack Compose, Material 3 | Native Android client | Scaffold |

---

## Getting Started

### Prerequisites

- **Docker Compose** `2.23.1+`
- **Java 21** (Maven Wrapper `./mvnw` included)
- **Node.js 20+** & `npm`

### 1. Clone & Setup Environment

```bash
git clone https://github.com/ThanhMiLa/reallive.git
cd reallive

# Required for Docker Compose & Media Worker
cp .env.example .env
cp media-worker/.env.example media-worker/.env
```

Copy `.env.example` to `.env` inside each application module you plan to run locally (`api-gateway`, `*-service`, `web-app`) and fill in any required credentials.

### 2. Start Infrastructure & Media Stack

Starts PostgreSQL, MongoDB, Redis, Kafka, MediaMTX (`1935`), OpenResty Edge (`8898`), and Media Worker (`8090`):

```bash
docker compose up -d --wait
```

### 3. Run Services

Run each service from its own directory:

```bash
# Java services (api-gateway, user-service, channel-service, stream-service, payment-service, notification-service)
cd <service-dir> && ./mvnw spring-boot:run

# Chat service (http://localhost:3001)
cd chat-service && npm ci && npm run start:dev
```

> **Tip:** Start `stream-service` (`8082`) when testing live streaming—`media-server` and `media-edge` call it for JWKS verification and stream webhooks.

### 4. Run Web App

```bash
cd web-app && npm ci && npm run dev
```

---

## Documentation

Detailed design, architecture, contract, and risk documents live under [`docs/`](docs/):

| Category | Documents |
| :--- | :--- |
| **Product** | [Overview](docs/product/Overview.md) · [Features](docs/product/Features.md) · [Actor Roles](docs/product/Actor_Roles.md) |
| **Architecture** | [System Architecture](docs/architecture/System%20Architecture.md) · [Streaming Flow](docs/architecture/Streaming%20Architecture%20and%20Flow.md) · [Livestream CCU](docs/architecture/Livestream%20CCU%20Architecture%20and%20Flow.md) · [Thumbnail Pipeline](docs/architecture/Livestream%20Thumbnail%20Architecture%20and%20Flow.md) · [Livestream Notifications](docs/architecture/Livestream%20Notification%20Architecture%20and%20Flow.md) · [VNPay Coin Deposit](docs/architecture/VNPAY%20Coin%20Deposit%20Architecture%20and%20Flow.md) |
| **Data & Contracts** | [Data Model](docs/data-model/Data%20Model.md) · [Service Contracts](docs/contracts/README.md) · [Auth State Contract](docs/contracts/Auth%20State.md) · [Channel Profile Updates](docs/contracts/Channel%20Profile%20Updates.md) |
| **Testing & Benchmarks** | [HLS Edge Benchmark](docs/testing/HLS%20Edge%20Benchmark.md) · [Chat MVP Testing](docs/testing/Chat%20MVP.md) |
