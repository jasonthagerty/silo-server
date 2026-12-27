-- +goose Up
-- When the server last began to read the document of a tuner's own guide
-- (livetv.GuideSource.TunerReadAt). It is written before the download and put
-- back when no document came. NULL while the tuner the source names has given
-- none, and for every other guide source.
ALTER TABLE public.tv_epg_sources
    ADD COLUMN tuner_read_at timestamptz;

-- +goose Down
ALTER TABLE public.tv_epg_sources DROP COLUMN tuner_read_at;
