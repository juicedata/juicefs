#!/bin/bash -e
REDIS_CSC_QUERY="client-cache=false&client-cache-size=500&client-cache-expire=60s&client-cache-preload=100"

retry() {
    local retries=5
    local delay=3
    for i in $(seq 1 $retries); do
        set +e
        ( set -e; "$@" )
        exit=$?
        set -e
        if [ $exit == 0 ]; then
            echo "run $@ succceed"
            return $exit
        elif [ $i ==  $retries ]; then
            echo "Retry failed after $i attempts."
            exit $exit
        else
            echo "Retry in $delay seconds..."
            sleep $delay
        fi
    done
}

# Tell whether a pid belongs to a tiup playground: either its executable lives
# under the tiup home, or its name matches a known playground component. Used to
# keep kill_tiup_playground from signalling unrelated processes.
is_tiup_component() {
    local pid=$1 tiup_home=$2 exe comm
    exe=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
    if [ -n "$exe" ] && [ -n "$tiup_home" ]; then
        case "$exe" in
            "$tiup_home"/*) return 0 ;;
        esac
    fi
    # /proc/<pid>/exe is unavailable on macOS and may be unreadable for a
    # foreign owner; fall back to the process name, which ps truncates to 15
    # characters, hence the prefix patterns.
    comm=$(ps -p "$pid" -o comm= 2>/dev/null | tr -d '[:space:]')
    comm=${comm##*/}
    case "$comm" in
        tiup*|playground|pd-server|tikv-server|tidb-server|tiflash*|tiproxy*|prometheus*|grafana*|ng-monitoring*) return 0 ;;
    esac
    return 1
}

# Reap a tiup playground and every process it spawned. Killing only the tiup
# parent orphans its pd-server/tikv-server/tidb-server children, which keep
# holding the cluster ports and poison the next retry attempt with
# "mismatch cluster id" / "connection refused" errors. Clean up the data dir
# and kill whoever still holds the given ports (by their actual PIDs).
#
# Two filters keep this from hitting innocent bystanders:
#   * -sTCP:LISTEN, because `lsof -i tcp:<port>` also reports *clients* of that
#     port. A running JuiceFS mount keeps connections to TiDB on 4000, so an
#     unfiltered kill takes the mount down together with the server, leaving a
#     wedged mount point behind (see #7458).
#   * is_tiup_component, so that even a listener is only killed when it really
#     belongs to the playground.
kill_tiup_playground() {
    local tiup_bin=$1
    shift
    local tiup_home
    tiup_home=$(dirname "$(dirname "$tiup_bin")")
    local port pid
    for port in "$@"; do
        for pid in $(lsof -ti tcp:"$port" -sTCP:LISTEN 2>/dev/null || true); do
            if is_tiup_component "$pid" "$tiup_home"; then
                kill -9 "$pid" 2>/dev/null || true
            else
                echo "kill_tiup_playground: keep pid $pid ($(ps -p "$pid" -o comm= 2>/dev/null | tr -d '[:space:]')) listening on $port, not a tiup component"
            fi
        done
    done
    "$tiup_bin" clean --all >/dev/null 2>&1 || true
    return 0
}

# Dump why a playground failed: its own log plus any kernel OOM-killer records,
# the usual reason a freshly bootstrapped pd-server/tikv-server dies within
# seconds on a CI runner.
dump_playground_diagnostics() {
    local log=$1
    echo "=== $log ==="
    cat "$log" 2>/dev/null || true
    echo "=== kernel OOM messages ==="
    { dmesg 2>/dev/null || sudo dmesg 2>/dev/null; } | grep -iE "out of memory|oom-kill|killed process" | tail -20 || true
    return 0
}

TIUP_PLAYGROUND_VERSION="v1.17.1"
TIUP_CLUSTER_VERSION="stable-1" # Cache key only. Resolve the actual version at startup.

cached_tiup_cluster_version() {
    local components="$1/components" mode=$2 dir ver
    for dir in "$components"/tikv/v*; do
        ver=${dir##*/}
        [[ "$ver" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || continue
        [[ -x "$dir/tikv-server" && -x "$components/pd/$ver/pd-server" ]] || continue
        [[ "$mode" == tikv || -x "$components/tidb/$ver/tidb-server" ]] || continue
        echo "$ver"
    done | sort -V | tail -n 1
}

previous_tiup_cluster_version() {
    local tiup=$1 mode=$2 os arch comp list version
    local components=(pd tikv) lists=()
    [[ "$mode" == tidb ]] && components+=(tidb)
    os=$(uname -s | tr '[:upper:]' '[:lower:]')
    case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) return 1 ;; esac
    for comp in "${components[@]}"; do
        list=$("$tiup" list "$comp") || return 1
        lists+=("$list")
    done

    # Skip the newest release, then pick the first version shared by all components.
    version=$(printf '%s\n' "${lists[@]}" |
        awk -v platform="$os/$arch" '$1 ~ /^v[0-9]+\.[0-9]+\.[0-9]+$/ && index($NF, platform) {print $1}' |
        sort -Vr | uniq -c | awk -v n="${#components[@]}" 'NR > 1 && $1 == n {print $2; exit}')
    if [[ -z "$version" ]]; then
        echo "No previous stable version available for $mode on $os/$arch" >&2
        return 1
    fi
    echo "$version"
}

# Resolve a shared TIUP_HOME so both runner and sudo/root steps reuse the
# GitHub Actions cache at /home/runner/.tiup.
resolve_tiup_home() {
    local user
    user=$(whoami)
    if [[ -n "${TIUP_HOME:-}" ]]; then
        echo "$TIUP_HOME"
    elif [[ -d /home/runner ]]; then
        echo "/home/runner/.tiup"
    elif [[ "$user" == "root" ]]; then
        echo "/root/.tiup"
    else
        echo "Unknown user $user" >&2
        return 1
    fi
}

fix_tiup_cache_ownership() {
    local tiup_home=$1
    if [[ "$(whoami)" == "root" && "$tiup_home" == "/home/runner/.tiup" ]]; then
        chown runner:runner "$tiup_home" 2>/dev/null || true
        chown -R runner:runner \
            "$tiup_home/bin" \
            "$tiup_home/components" \
            "$tiup_home/manifests" \
            "$tiup_home/tiup.toml" 2>/dev/null || true
    fi
}

install_tikv(){
    [[ ! -d tcli ]] && git clone https://github.com/c4pt0r/tcli
    make -C tcli && sudo cp tcli/bin/tcli /usr/local/bin
    # retry because of: https://github.com/pingcap/tiup/issues/2057
    echo 'head -1' > /tmp/head.txt
    if lsof -i:2379 && pgrep pd-server && timeout 10 tcli -pd 127.0.0.1:2379 < /tmp/head.txt; then
        echo "TiKV is already running and healthy"
        return 0
    fi
    user=$(whoami)
    echo user is $user
    tiup_home=$(resolve_tiup_home)
    export TIUP_HOME="$tiup_home"
    export PATH="$tiup_home/bin:$PATH"
    tiup="$tiup_home/bin/tiup"
    if [[ ! -x "$tiup" ]]; then
        curl --proto '=https' --tlsv1.2 -sSf https://tiup-mirrors.pingcap.com/install.sh | TIUP_HOME="$tiup_home" sh
    fi
    echo tiup is $tiup
    echo $(whoami) $(pwd)
    # Reap orphaned pd-server/tikv-server left behind by a previous retry
    # attempt so a fresh cluster can bootstrap cleanly, see tiup#2057.
    kill_tiup_playground "$tiup" 2379 2380 20160 20180
    TIUP_CLUSTER_VERSION=$(cached_tiup_cluster_version "$tiup_home" tikv)
    playground_bin="$tiup_home/components/playground/$TIUP_PLAYGROUND_VERSION/tiup-playground"
    pd_bin="$tiup_home/components/pd/$TIUP_CLUSTER_VERSION/pd-server"
    tikv_bin="$tiup_home/components/tikv/$TIUP_CLUSTER_VERSION/tikv-server"
    if [[ -x "$playground_bin" && -x "$pd_bin" && -x "$tikv_bin" ]]; then
        echo "Using cached TiUP components from $tiup_home"
        "$tiup" "playground:$TIUP_PLAYGROUND_VERSION" "$TIUP_CLUSTER_VERSION" \
            --mode tikv-slim --without-monitor \
            --pd.binpath "$pd_bin" --kv.binpath "$tikv_bin" > tikv.log 2>&1 &
    else
        # Drop stale manifest pointers so tiup re-resolves the current component
        # manifest version instead of a pruned one, see https://github.com/pingcap/tiup/issues/2057
        rm -f "$tiup_home/manifests/snapshot.json" "$tiup_home/manifests/timestamp.json"
        TIUP_CLUSTER_VERSION=$(previous_tiup_cluster_version "$tiup" tikv) || exit 1
        # Pin playground to skip the background update check racing with root manifest updates.
        "$tiup" "playground:$TIUP_PLAYGROUND_VERSION" "$TIUP_CLUSTER_VERSION" \
            --mode tikv-slim --without-monitor > tikv.log 2>&1 &
    fi
    pid=$!
    timeout=60
    count=0
    while true; do
        # Check if tiup playground process is still alive
        if ! kill -0 $pid 2>/dev/null; then
            echo "tiup playground process (pid=$pid) exited unexpectedly."
            dump_playground_diagnostics tikv.log
            kill_tiup_playground "$tiup" 2379 2380 20160 20180
            exit 1
        fi
        echo 'head -1' > /tmp/head.txt
        # Bound the probe with timeout: tcli keeps an internal PD client that
        # retries forever, so if pd-server dies mid-probe the readiness check
        # would hang and mask the timeout below (never dumping tikv.log).
        lsof -i:2379 && pgrep pd-server && timeout 10 tcli -pd 127.0.0.1:2379 < /tmp/head.txt && exit_code=0 || exit_code=$?
        if [ $exit_code -eq 0 ]; then
            fix_tiup_cache_ownership "$tiup_home"
            echo "TiKV is running."
            exit 0
        fi
        sleep 1
        count=$((count+1))
        if [ $count -eq $timeout ]; then
            echo "TiKV failed to start within $timeout seconds."
            dump_playground_diagnostics tikv.log
            kill -9 $pid 2>/dev/null || true
            kill_tiup_playground "$tiup" 2379 2380 20160 20180
            exit 1
        fi
    done
}

install_tidb(){
    # Reuse a healthy playground instead of rebuilding it: tearing the cluster
    # down on every workflow step wipes the metadata of volumes that earlier
    # steps left mounted (see #7458). install_tikv has the same guard.
    if lsof -i:4000 -sTCP:LISTEN && pgrep pd-server && timeout 10 mysql -h127.0.0.1 -P4000 -uroot -e "select version();"; then
        echo "TiDB is already running and healthy"
        return 0
    fi
    user=$(whoami)
    echo user is $user
    tiup_home=$(resolve_tiup_home)
    export TIUP_HOME="$tiup_home"
    export PATH="$tiup_home/bin:$PATH"
    tiup="$tiup_home/bin/tiup"
    if [[ ! -x "$tiup" ]]; then
        curl --proto '=https' --tlsv1.2 -sSf https://tiup-mirrors.pingcap.com/install.sh | TIUP_HOME="$tiup_home" sh
    fi
    echo tiup is $tiup
    
    # Reap orphaned pd-server/tikv-server/tidb-server left behind by a previous
    # retry attempt so a fresh cluster can bootstrap cleanly, see tiup#2057.
    kill_tiup_playground "$tiup" 4000 10080 2379 2380 20160 20180
    TIUP_CLUSTER_VERSION=$(cached_tiup_cluster_version "$tiup_home" tidb)
    playground_bin="$tiup_home/components/playground/$TIUP_PLAYGROUND_VERSION/tiup-playground"
    pd_bin="$tiup_home/components/pd/$TIUP_CLUSTER_VERSION/pd-server"
    tikv_bin="$tiup_home/components/tikv/$TIUP_CLUSTER_VERSION/tikv-server"
    tidb_bin="$tiup_home/components/tidb/$TIUP_CLUSTER_VERSION/tidb-server"
    if [[ -x "$playground_bin" && -x "$pd_bin" && -x "$tikv_bin" && -x "$tidb_bin" ]]; then
        echo "Using cached TiUP components from $tiup_home"
        "$tiup" "playground:$TIUP_PLAYGROUND_VERSION" "$TIUP_CLUSTER_VERSION" \
            --tiflash 0 --without-monitor \
            --pd.binpath "$pd_bin" --kv.binpath "$tikv_bin" --db.binpath "$tidb_bin" > tidb.log 2>&1 &
    else
        # Drop stale manifest pointers so tiup re-resolves the current component
        # manifest version instead of a pruned one, see https://github.com/pingcap/tiup/issues/2057
        rm -f "$tiup_home/manifests/snapshot.json" "$tiup_home/manifests/timestamp.json"
        TIUP_CLUSTER_VERSION=$(previous_tiup_cluster_version "$tiup" tidb) || exit 1
        "$tiup" "playground:$TIUP_PLAYGROUND_VERSION" "$TIUP_CLUSTER_VERSION" \
            --tiflash 0 --without-monitor > tidb.log 2>&1 &
    fi
    pid=$!
    timeout=60
    count=0
    while true; do
        lsof -i:4000 && pgrep pd-server && timeout 10 mysql -h127.0.0.1 -P4000 -uroot -e "select version();" && exit_code=0 || exit_code=$?
        if [ $exit_code -eq 0 ]; then
            fix_tiup_cache_ownership "$tiup_home"
            echo "TiDB is running."
            exit 0
        fi
        sleep 1
        count=$((count+1))
        if [ $count -eq $timeout ]; then
            echo "TiDB failed to start within $timeout seconds."
            dump_playground_diagnostics tidb.log
            kill -9 $pid 2>/dev/null || true
            kill_tiup_playground "$tiup" 4000 10080 2379 2380 20160 20180
            exit 1
        fi
    done
}

wait_mysql_ready() {
    local engine=$1
    local user=$2
    local password=$3
    local host=$4
    local port=$5
    local mysql_args=(-u"$user" -h "$host" -P "$port")
    if [ -n "$password" ]; then
        mysql_args+=("-p$password")
    fi

    for i in $(seq 1 60); do
        if mysqladmin --connect-timeout=1 --protocol=TCP "${mysql_args[@]}" ping --silent >/dev/null 2>&1 && \
            mysql --connect-timeout=1 --protocol=TCP "${mysql_args[@]}" -e "SELECT 1" >/dev/null 2>&1; then
            echo "$engine is ready at $host:$port"
            return 0
        fi
        echo "Waiting for $engine at $host:$port ($i/60)..."
        sleep 2
    done

    echo "$engine at $host:$port is not ready after 120 seconds"
    ss -tlnp 2>/dev/null | grep ":$port " || true
    if [ "$engine" == "mariadb" ]; then
        docker ps -a --filter name=^/mdb$ || true
        docker logs --tail 50 mdb || true
    else
        sudo systemctl status mysql.service --no-pager 2>/dev/null || true
        sudo journalctl -u mysql --no-pager -n 20 2>/dev/null || true
    fi
    return 1
}

start_meta_engine(){
    meta=$1
    storage=$2
    if [ "$meta" == "mysql" ]; then
        sudo systemctl start mysql.service || return 1
        wait_mysql_ready mysql root root 127.0.0.1 3306 || return 1
    elif [ "$meta" == "redis" ]; then
        sudo .github/scripts/apt_install.sh  redis-tools redis-server
    elif [ "$meta" == "tikv" ]; then
        retry install_tikv
    elif [ "$meta" == "badger" ]; then
        sudo go get github.com/dgraph-io/badger/v3
    elif [ "$meta" == "mariadb" ]; then
        if lsof -i:3306; then
            echo "mariadb is already running"
        else
            docker run -p 127.0.0.1:3306:3306  --name mdb -e MARIADB_ROOT_PASSWORD=root -d mariadb:latest || return 1
        fi
        wait_mysql_ready mariadb root root 127.0.0.1 3306 || return 1
    elif [ "$meta" == "tidb" ]; then
        retry install_tidb
        mysql -h127.0.0.1 -P4000 -uroot -e "set global tidb_enable_noop_functions=1;"
    elif [ "$meta" == "etcd" ]; then
        sudo .github/scripts/apt_install.sh etcd-server etcd-client || \
            sudo .github/scripts/apt_install.sh etcd
        sudo systemctl unmask etcd etcd-server 2>/dev/null || true
        sudo systemctl start etcd 2>/dev/null || \
            sudo systemctl start etcd-server 2>/dev/null || true
        timeout=30
        count=0
        until curl -fsS http://localhost:2379/health >/dev/null 2>&1; do
            sleep 1
            count=$((count+1))
            if [ $count -eq $timeout ]; then
                echo "etcd failed to start within $timeout seconds."
                sudo journalctl -u etcd --no-pager | tail -50 || true
                sudo journalctl -u etcd-server --no-pager | tail -50 || true
                exit 1
            fi
        done
        echo "etcd is running."
    elif [ "$meta" == "fdb" ]; then
        if lsof -i:4500; then
            echo "fdb is already running"
        else  
            docker run --name fdb --rm -d -p 4500:4500 foundationdb/foundationdb:6.3.23
            sleep 5
            docker exec fdb fdbcli --exec "configure new single memory"
            echo "docker:docker@127.0.0.1:4500" > /home/runner/fdb.cluster
            fdbcli -C /home/runner/fdb.cluster --exec "status"
        fi
    elif [ "$meta" == "ob" ]; then
        docker rm obstandalone --force || echo "remove obstandalone failed"
        docker run -p 2881:2881 --name obstandalone -e MINI_MODE=1 -d oceanbase/oceanbase-ce
        sleep 60
        mysql -h127.0.0.1 -P2881 -uroot -e "ALTER SYSTEM SET _ob_enable_prepared_statement=TRUE;"
    elif [ "$meta" == "postgres" ]; then
        echo "start postgres"
        lsof -i:5432 || true
        if lsof -i:5432; then
            echo "postgres is already running"
        else
            # default max_connections is 100.
            docker run --name postgresql \
                -e POSTGRES_USER=postgres \
                -e POSTGRES_PASSWORD=postgres \
                -p 5432:5432 \
                -v /tmp/postgresql:/var/lib/postgresql \
                -d postgres \
                -N 300
            sleep 10
            docker exec -i postgresql psql -U postgres -c "SHOW max_connections;"
        fi
    fi
    
    if [ "$storage" == "minio" ]; then
        if ! docker ps | grep "chenyunhui/minio"; then
            docker run -d -p 9000:9000 --name minio \
                -e "MINIO_ACCESS_KEY=minioadmin" \
                -e "MINIO_SECRET_KEY=minioadmin" \
                -v /tmp/data:/data \
                -v /tmp/config:/root/.minio \
                chenyunhui/minio@sha256:a1a8bd4ac40ad7881a245bab97323e18f971e4d4cba2c2007ec1bedd21cbaba2 server /data
            sleep 3s
        fi
        [ ! -x mc ] && .github/scripts/download_mc.sh linux-amd64 ./mc && chmod +x mc
        ./mc alias set myminio http://localhost:9000 minioadmin minioadmin || ./mc alias set myminio http://127.0.0.1:9000 minioadmin minioadmin
    elif [ "$storage" == "gluster" ]; then
        dpkg -s glusterfs-server || .github/scripts/apt_install.sh glusterfs-server
        systemctl start glusterd.service
    elif [ "$meta" != "postgres" ] && [ "$storage" == "postgres" ]; then
        echo "start postgres"
        if lsof -i:5432; then
            echo "postgres is already running"
        else
            docker run --name postgresql \
                -e POSTGRES_USER=postgres \
                -e POSTGRES_PASSWORD=postgres \
                -p 5432:5432 \
                -v /tmp/data:/var/lib/postgresql/data \
                -d postgres
            sleep 10
        fi
    elif [ "$meta" != "mysql" ] && [ "$storage" == "mysql" ]; then
        echo "start mysql"
        sudo systemctl start mysql.service || return 1
        wait_mysql_ready mysql root root 127.0.0.1 3306 || return 1
    fi
}

get_meta_url(){
    meta=$1
    if [ "$meta" == "postgres" ]; then
        meta_url="postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable"
    elif [ "$meta" == "mysql" ]; then
        meta_url="mysql://root:root@(127.0.0.1)/test?max_open_conns=30"
    elif [ "$meta" == "redis" ]; then
        meta_url="redis://127.0.0.1:6379/1?${REDIS_CSC_QUERY}"
    elif [ "$meta" == "sqlite3" ]; then
        meta_url="sqlite3://test.db"
    elif [ "$meta" == "tikv" ]; then
        meta_url="tikv://127.0.0.1:2379/test"
    elif [ "$meta" == "badger" ]; then
        meta_url="badger:///tmp/test"
    elif [ "$meta" == "mariadb" ]; then
        meta_url="mysql://root:root@(127.0.0.1)/test?max_open_conns=30"
    elif [ "$meta" == "tidb" ]; then
        meta_url="mysql://root:@(127.0.0.1:4000)/test"
    elif [ "$meta" == "etcd" ]; then
        meta_url="etcd://localhost:2379/test"
    elif [ "$meta" == "fdb" ]; then
        meta_url="fdb:///home/runner/fdb.cluster?prefix=jfs"
    elif [ "$meta" == "ob" ]; then
        meta_url="mysql://root:@\\(127.0.0.1:2881\\)/test"
    else
        echo >&2 "<FATAL>: meta $meta is not supported"
        meta_url=""
        return 1
    fi
    echo $meta_url
    return 0
}

get_meta_url2(){
    meta=$1
    if [ "$meta" == "postgres" ]; then
        meta_url="postgres://postgres:postgres@127.0.0.1:5432/test2?sslmode=disable"
    elif [ "$meta" == "mysql" ]; then
        meta_url="mysql://root:root@(127.0.0.1)/test2?max_open_conns=30"
    elif [ "$meta" == "redis" ]; then
        meta_url="redis://127.0.0.1:6379/2?${REDIS_CSC_QUERY}"
    elif [ "$meta" == "sqlite3" ]; then
        meta_url="sqlite3://test2.db"
    elif [ "$meta" == "tikv" ]; then
        meta_url="tikv://127.0.0.1:2379/jfs2"
    elif [ "$meta" == "badger" ]; then
        meta_url="badger:///tmp/test2"
    elif [ "$meta" == "mariadb" ]; then
        meta_url="mysql://root:root@(127.0.0.1)/test2?max_open_conns=30"
    elif [ "$meta" == "tidb" ]; then
        meta_url="mysql://root:@(127.0.0.1:4000)/test2"
    elif [ "$meta" == "etcd" ]; then
        meta_url="etcd://localhost:2379/test2"
    elif [ "$meta" == "fdb" ]; then
        meta_url="fdb:///home/runner/fdb.cluster?prefix=jfs2"
    elif [ "$meta" == "ob" ]; then
        meta_url="mysql://root:@\\(127.0.0.1:2881\\)/test2"
    else
        echo >&2 "<FATAL>: meta $meta is not supported"
        meta_url=""
        return 1
    fi
    echo $meta_url
    return 0
}

create_database(){
    meta_url=$1
    db_name=$(basename $meta_url | awk -F? '{print $1}')
    if [[ "$meta_url" == mysql* ]]; then
        user=$(echo $meta_url |  awk -F/ '{print $3}' | awk -F@ '{print $1}' | awk -F: '{print $1}')
        password=$(echo $meta_url |  awk -F/ '{print $3}' | awk -F@ '{print $1}' | awk -F: '{print $2}')
        test -n "$password" && password="-p$password" || password=""
        host=$(basename $(dirname $meta_url) | awk -F@ '{print $2}'| sed 's/(//g' | sed 's/)//g' | awk -F: '{print $1}')
        port=$(basename $(dirname $meta_url) | awk -F@ '{print $2}'| sed 's/(//g' | sed 's/)//g' | awk -F: '{print $2}')
        test -z "$port" && port="3306"
        echo user=$user, password=$password, host=$host, port=$port, db_name=$db_name
        if [ "$#" -eq 2 ]; then
            echo isolation_level=$2
            mysql -u$user $password -h $host -P $port -e "set global transaction isolation level $2;"
            mysql -u$user $password -h $host -P $port -e "show variables like '%isolation%;'"
        fi
        mysql -u$user $password -h $host -P $port -e "drop database if exists $db_name; create database $db_name;"
        elif [[ "$meta_url" == postgres* ]]; then
            export PGPASSWORD="postgres"
            printf "\set AUTOCOMMIT on\ndrop database if exists $db_name; create database $db_name; " |  psql -U postgres -h localhost
        if [ "$#" -eq 2 ]; then
            echo isolation_level=$2
            printf "\set AUTOCOMMIT on\nALTER DATABASE $db_name SET DEFAULT_TRANSACTION_ISOLATION TO '$2';" |  psql -U postgres -h localhost
        fi
    fi
}
