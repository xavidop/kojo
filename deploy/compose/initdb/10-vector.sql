-- Runs once, when Postgres creates its data directory. kōjō's team memory
-- stores embeddings in pgvector columns.
CREATE EXTENSION IF NOT EXISTS vector;
