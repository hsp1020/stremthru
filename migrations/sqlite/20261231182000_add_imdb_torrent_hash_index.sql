-- +goose Up
CREATE INDEX IF NOT EXISTS `imdb_torrent_idx_hash_tid` ON `imdb_torrent` (`hash`, `tid`);

-- +goose Down
DROP INDEX IF EXISTS `imdb_torrent_idx_hash_tid`;
