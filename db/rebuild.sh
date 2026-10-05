sudo -u postgres dropdb hsoj
sudo -u postgres createdb hsoj
sudo -u postgres psql hsoj -f db/schema.sql > /dev/null
sudo pkill -x judge-worker
redis-cli -n 0 DEL oj:judge:jobs oj:judge:results oj:judge:dead
redis-cli -n 0 --scan --pattern "oj:idempotency:*" | xargs -r redis-cli -n 0 DEL
