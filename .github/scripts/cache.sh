#!/bin/bash -e
dpkg -s redis-server || .github/scripts/apt_install.sh  redis-tools redis-server
dpkg -s fio || .github/scripts/apt_install.sh fio
source .github/scripts/common/common.sh
source .github/scripts/start_meta_engine.sh
[[ -z "$META" ]] && META=sqlite3
start_meta_engine $META minio
META_URL=$(get_meta_url $META)
if [[ "$META" == "sqlite3" ]]; then
    META_URL="sqlite3:///tmp/cache-${PPID}-$$.db"
fi

test_warmup_in_background(){
    prepare_test
    ./juicefs format $META_URL myjfs --trash-days 0
    ./juicefs mount $META_URL /tmp/jfs -d
    dd if=/dev/zero of=/tmp/jfs/test bs=1M count=1024
    ./juicefs warmup /tmp/jfs/test --evict
    ./juicefs warmup /tmp/jfs/test --background
    wait_warmup_finish /tmp/jfs/test 100
    ./juicefs warmup /tmp/jfs/test --background --evict 
    wait_warmup_finish /tmp/jfs/test 0
}

test_batch_warmup(){
    prepare_test
    ./juicefs format $META_URL myjfs --trash-days 0
    ./juicefs mount $META_URL /tmp/jfs -d
    rm -f file.list
    file_count=11000
    time seq 1 $file_count | xargs -P 8 -I {} sh -c 'echo {} > /tmp/jfs/test_{}; echo /tmp/jfs/test_{} >> file.list'
    # time for i in $(seq 1 $file_count); do echo $i > /tmp/jfs/test_$i; echo /tmp/jfs/test_$i >> file.list; done
    ./juicefs warmup -f file.list 2>&1 | tee warmup.log
    files=$(get_cache_file_count)
    [[ $files -ne $file_count ]] && echo "warmup failed, expect $file_count files, actual $files" && exit 1 || true
    ./juicefs warmup -f file.list --check 2>&1 | tee warmup.log
    files=$(get_cache_file_count)
    [[ $files -ne $file_count ]] && echo "warmup failed, expect $file_count files, actual $files" && exit 1 || true
    grep "(100.0%)" warmup.log || (echo "warmup failed, expect 100.0% warmup" && exit 1)
    ./juicefs warmup -f file.list --evict 2>&1 | tee warmup.log 
    files=$(get_cache_file_count)
    [[ $files -ne $file_count ]] && echo "warmup evict failed, expect $file_count files, actual $files" && exit 1 || true
    ./juicefs warmup -f file.list --check 2>&1 | tee warmup.log
    files=$(get_cache_file_count)
    [[ $files -ne $file_count ]] && echo "warmup evict failed, expect $file_count files, actual $files" && exit 1 || true
    grep "(0.0%)" warmup.log || (echo "warmup failed, expect 0.0% warmup" && exit 1)

    ./juicefs warmup /tmp/jfs/test* 2>&1 | tee warmup.log
    files=$(get_cache_file_count)
    [[ $files -ne $file_count ]] && echo "warmup failed, expect $file_count files, actual $files" && exit 1 || true
}

test_kernel_writeback_cache(){
    prepare_test
    ./juicefs format $META_URL myjfs --trash-days 0
    ./juicefs mount $META_URL /tmp/jfs -d -o writeback_cache
    mkdir /tmp/jfs/fio
    runtime=15
    cat /tmp/jfs/.stats | grep fuse | grep 'juicefs_fuse_written_size_bytes_sum\|juicefs_fuse_ops_total_write'
    fio --name=seq_write_test --rw=write --bs=10 --size=4M --numjobs=8 --nrfiles=1 --runtime=$runtime --time_based --group_reporting --directory=/tmp/jfs/fio | tee fio.log
    cat /tmp/jfs/.stats | grep fuse | grep 'juicefs_fuse_written_size_bytes_sum\|juicefs_fuse_ops_total_write'
    bytes=$(cat /tmp/jfs/.stats | grep juicefs_fuse_written_size_bytes_sum | awk '{print $2}')
    ops=$(cat /tmp/jfs/.stats | grep juicefs_fuse_ops_total_write | awk '{print $2}')
    [[ $((bytes/ops)) -lt 10240 ]] && echo "writeback_cache may not enabled" && exit 1 || true
}

test_o_tmpfile(){
    prepare_test
    ./juicefs format $META_URL myjfs --trash-days 0
    ./juicefs mount $META_URL /tmp/jfs -d -o writeback_cache
    TEST_DIR="/tmp/jfs/tmp"
    mkdir -p "$TEST_DIR"

    cat > /tmp/test_otmp.c << 'EOF'
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <unistd.h>
#include <errno.h>
#include <string.h>
int main() {
    int fd = openat(AT_FDCWD, "/tmp/jfs/tmp", O_RDWR|O_EXCL|O_CLOEXEC|O_TMPFILE, 0600);
    if (fd < 0) {
        perror("openat");
        return 1;
    }
    puts("openat ok");
    if (write(fd, "x", 1) < 0) perror("write");
    if (close(fd) < 0) {
        printf("close: %s\n", strerror(errno));
        return 1;
    }
    puts("close ok");
    return 0;
}
EOF
    gcc -o /tmp/test_otmp /tmp/test_otmp.c
    /tmp/test_otmp
    result=$?
    if [ $result -ne 0 ]; then
        echo "TEST FAILED: close fail"
        exit 1
    else
        echo "TEST PASSED"
    fi
}

test_cache_items(){
    do_test_cache_items 2-random
}

test_cache_items_lru(){
    do_test_cache_items lru
}

do_test_cache_items(){
    cache_eviction=$1
    prepare_test
    ./juicefs format $META_URL myjfs
    cache_items=500
    ./juicefs mount $META_URL /tmp/jfs -d --cache-items $cache_items --cache-eviction $cache_eviction
    seq 1 $((cache_items*2)) | xargs -P 8 -I {} sh -c 'echo {} > /tmp/jfs/test_{};'
    ./juicefs warmup /tmp/jfs/
    ./juicefs warmup /tmp/jfs/ --check 2>&1 | tee warmup.log
    ratio=$(get_warmup_ratio)
    [[ $ratio -lt 55 ]] || (echo "ratio should less than 55%" && exit 1)
}

test_evict_on_writeback(){
    prepare_test
    ./juicefs format $META_URL myjfs --compress zstd
    ./juicefs mount $META_URL /tmp/jfs -d --writeback --upload-delay 3s
    dd if=/dev/urandom of=/tmp/test bs=1M count=200
    cp /tmp/test /tmp/jfs/test
    sleep 3
    stageBlocks=$(grep "juicefs_staging_blocks" /tmp/jfs/.stats | awk '{print $2}')
    [[ $stageBlocks -eq 0 ]] && echo "stage blocks should not be 0" && exit 1 || true
    ./juicefs warmup /tmp/jfs/test --evict
    wait_stage_uploaded
    compare_md5sum /tmp/test /tmp/jfs/test
}

test_remount_on_writeback(){
    prepare_test
    ./juicefs format $META_URL myjfs --compress lz4
    ./juicefs mount $META_URL /tmp/jfs -d --writeback --upload-delay 3s
    dd if=/dev/urandom of=/tmp/test bs=1M count=200
    cp /tmp/test /tmp/jfs/test
    umount_jfs /tmp/jfs $META_URL
    ./juicefs mount $META_URL /tmp/jfs -d --writeback
    sleep 3
    stage_size=$(du -shm $(get_rawstaging_dir) | awk '{print $1}')
    [[ $stage_size -gt 2 ]] && echo "stage size should not great than 2M" && exit 1 || true
    ./juicefs warmup /tmp/jfs/test --evict
    compare_md5sum /tmp/test /tmp/jfs/test
}

test_writeback_threshold_size_stage_small_file(){
    prepare_test
    ./juicefs format $META_URL myjfs --compress lz4
    ./juicefs mount $META_URL /tmp/jfs -d --writeback --upload-delay 1h --writeback-threshold-size 8M

    dd if=/dev/urandom of=/tmp/small-threshold-test bs=1M count=4 status=none
    cp /tmp/small-threshold-test /tmp/jfs/small-threshold-test
    sleep 3

    stage_blocks=$(get_staging_blocks)
    [[ "$stage_blocks" -gt 0 ]] || (echo "small file should be staged when writeback-threshold-size is 8M, actual stage_blocks=$stage_blocks" && exit 1)

    stage_files=$(get_staging_file_count)
    [[ "$stage_files" -gt 0 ]] || (echo "raw staging files should exist for small file, actual stage_files=$stage_files" && exit 1)
}

test_writeback_threshold_size_bypass_large_file(){
    prepare_test
    ./juicefs format $META_URL myjfs --compress lz4
    ./juicefs mount $META_URL /tmp/jfs -d --writeback --upload-delay 1h --writeback-threshold-size 1M

    dd if=/dev/urandom of=/tmp/large-threshold-test bs=1M count=4 status=none
    cp /tmp/large-threshold-test /tmp/jfs/large-threshold-test
    sleep 3

    stage_blocks=$(get_staging_blocks)
    [[ "$stage_blocks" -eq 0 ]] || (echo "large file should bypass staging when writeback-threshold-size is 1M, actual stage_blocks=$stage_blocks" && exit 1)

    stage_files=$(get_staging_file_count)
    [[ "$stage_files" -eq 0 ]] || (echo "raw staging files should be empty for large file bypass, actual stage_files=$stage_files" && exit 1)

    compare_md5sum /tmp/large-threshold-test /tmp/jfs/large-threshold-test
}

test_memory_cache_none(){
    do_test_memory_cache none
}

test_memory_cache_2_random(){
    do_test_memory_cache 2-random
}

test_memory_cache_lru_fallback(){
    prepare_test
    ./juicefs format $META_URL myjfs --compress lz4
    ./juicefs mount $META_URL /tmp/jfs -d --cache-dir memory --cache-size 100M --cache-eviction lru
    eviction=$(get_cache_eviction)
    [[ "$eviction" == "2-random" ]] || (echo "memory cache should fallback to 2-random, actual is $eviction" && exit 1)

    dd if=/dev/zero of=/tmp/jfs/test bs=1M count=200
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    ratio=$(get_warmup_ratio)
    [[ "$ratio" -gt 40 && "$ratio" -lt 60 ]] || (echo "ratio($ratio) should between 40% and 60% after lru fallback" && exit 1)
}

test_cache_eviction_invalid_fallback(){
    prepare_test
    ./juicefs format $META_URL myjfs
    ./juicefs mount $META_URL /tmp/jfs -d --cache-size 100M --cache-eviction invalid-policy
    eviction=$(get_cache_eviction)
    [[ "$eviction" == "2-random" ]] || (echo "invalid cache-eviction should fallback to 2-random, actual is $eviction" && exit 1)
}

do_test_memory_cache(){
    cache_eviction=$1
    prepare_test
    ./juicefs format $META_URL myjfs --compress lz4
    ./juicefs mount $META_URL /tmp/jfs -d --cache-dir memory --cache-size 100M --cache-eviction $cache_eviction
    dd if=/dev/zero of=/tmp/jfs/test bs=1M count=200
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    ratio=$(get_warmup_ratio)
    if [[ $cache_eviction == "2-random" ]]; then
        [[ "$ratio" -gt 40 && "$ratio" -lt 60   ]] || (echo "ratio($ratio) should between 40% and 60%" && exit 1)
    elif [[ $cache_eviction == "none" ]]; then
        [[ "$ratio" -gt 40 && "$ratio" -lt 60   ]] || (echo "ratio($ratio) should between 40% and 60%" && exit 1)
    fi
    ./juicefs warmup /tmp/jfs/test --evict
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    ratio=$(get_warmup_ratio)
    [[ "$ratio" = 0 ]] || (echo "ratio($ratio) should less than 0" && exit 1)
}

test_cache_expired(){
    do_test_cache_expired /var/jfsCache/myjfs 2-random
}

test_cache_expired_memory(){
    do_test_cache_expired memory 2-random
}

test_cache_expired_lru(){
    do_test_cache_expired /var/jfsCache/myjfs lru
}

do_test_cache_expired(){
    cache_dir=$1
    cache_eviction=$2
    [[ -z $cache_eviction ]] && cache_eviction=2-random
    prepare_test
    ./juicefs format $META_URL myjfs
    ./juicefs mount $META_URL /tmp/jfs -d --cache-dir $cache_dir --cache-expire 3s --cache-eviction $cache_eviction
    dd if=/dev/zero of=/tmp/jfs/test bs=1M count=200
    for i in $(seq 1 1100); do
        dd if=/dev/zero of=/tmp/jfs/test$i bs=32k count=1 status=none
    done
    ./juicefs warmup /tmp/jfs/ 2>&1 | tee warmup.log
    sleep 15
    ./juicefs warmup /tmp/jfs/ --check 2>&1 | tee warmup.log
    grep "(0.0%)" warmup.log || (echo "cache should expired" && exit 1)
}

test_cache_large_write(){
    prepare_test
    ./juicefs format $META_URL myjfs
    ./juicefs mount $META_URL /tmp/jfs -d -v
    dd if=/dev/zero of=/tmp/jfs/test bs=1M count=200
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    ratio=$(get_warmup_ratio)
    [[ "$ratio" = 0 ]] || (echo "ratio($ratio) should less than 0" && exit 1)
    ./juicefs mount $META_URL /tmp/jfs -d --cache-large-write 
    dd if=/dev/zero of=/tmp/jfs/test1 bs=1M count=200
    ./juicefs warmup /tmp/jfs/test1 --check 2>&1 | tee warmup.log
    # TODO: should check the ratio
    check_warmup_log 90
}

test_cache_mode(){
    prepare_test
    ./juicefs format $META_URL myjfs
    cache_mode=$(printf "%03o" $((RANDOM % 512)))
    echo "cache mode is $cache_mode"
    ./juicefs mount $META_URL /tmp/jfs -d --cache-mode $cache_mode --writeback --upload-delay 3s
    dd if=/dev/zero of=/tmp/jfs/test bs=1M count=32
    ./juicefs warmup /tmp/jfs/test
    find $(get_raw_dir) -type f ! -perm $cache_mode -exec echo "perm of {} is incorrect" \; -exec false {} +
    find $(get_rawstaging_dir) -type f ! -perm $cache_mode -exec echo "perm of {} is incorrect" \; -exec false {} +
    sleep 5s 
    find $(get_raw_dir) -type f ! -perm $cache_mode -exec echo "perm of {} is incorrect" \; -exec false {} +
    find $(get_rawstaging_dir) -type f ! -perm $cache_mode -exec echo "perm of {} is incorrect" \; -exec false {} +
}

test_cache_compressed(){
    prepare_test
    ./juicefs format $META_URL myjfs --storage minio --bucket http://localhost:9000/test \
        --access-key minioadmin --secret-key minioadmin --compress lz4 --hash-prefix
    ./juicefs mount $META_URL /tmp/jfs -d 
    dd if=/dev/urandom of=/tmp/test bs=1M count=200
    cp /tmp/test /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test --evict
    ./juicefs warmup /tmp/jfs/test
    docker stop minio
    compare_md5sum /tmp/test /tmp/jfs/test
    docker start minio
}

test_cache_checksum_none(){
    do_test_cache_checksum none
}

test_cache_checksum_full(){
    do_test_cache_checksum full
}

test_cache_checksum_shrink(){
    do_test_cache_checksum shrink
}

test_cache_checksum_extend(){
    do_test_cache_checksum extend
}

do_test_cache_checksum(){
    checksum_level=$1
    prepare_test
    ./juicefs format $META_URL myjfs --compress lz4
    ./juicefs mount $META_URL /tmp/jfs -d --verify-cache-checksum $checksum_level
    mkdir -p /tmp/jfs/rand-rw
    fio --name=seq_rw --rw=readwrite --bsrange=1k-4k --size=80M --numjobs=4 --runtime=5 --time_based --group_reporting --filename=/tmp/jfs/req-rw
    fio --name=rand_rw   --rw=randrw --bsrange=1k-4k --size=80M --numjobs=4 --runtime=5 --time_based --group_reporting --directory=/tmp/jfs/rand-rw --nrfiles=1000 --filesize=4k
}

test_disk_full_2_random(){
    do_test_disk_full 2-random
}

test_disk_full_lru(){
    do_test_disk_full lru
}

test_disk_full_none(){
    do_test_disk_full none
}

do_test_disk_full(){
    cache_eviction=$1
    prepare_test
    mount_jfsCache1 1G
    ./juicefs format $META_URL myjfs 
    ./juicefs mount $META_URL /tmp/jfs -d --cache-dir /var/jfsCache1 --cache-eviction $cache_eviction --free-space-ratio 0.2
    dd if=/dev/zero of=/tmp/test bs=1M count=1200
    cp /tmp/test /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test
    sleep 3 # wait to free space
    df -h /var/jfsCache1
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    used_percent=$(df /var/jfsCache1 | tail -1  | awk '{print $5}' | tr -d %)
    echo "used percent is $used_percent"
    if [[ $cache_eviction == "2-random" || $cache_eviction == "lru" ]]; then 
        [[ $used_percent -gt 80 ]] && echo "used percent($used_percent) should not more than 80%" && exit 1 || true
    elif [[ $cache_eviction == "none" ]]; then
        # cache will not evict even reach the free-space-ratio.
        [[ $used_percent -lt 80 ]] && echo "used percent($used_percent) should not less than 80%" && exit 1 || true
    fi
}

test_lru_hotset_prefer_recent(){
    prepare_test
    ./juicefs format $META_URL myjfs
    ./juicefs mount $META_URL /tmp/jfs -d --cache-size 128M --cache-items 40 --cache-eviction lru

    mkdir -p /tmp/jfs/lru
    for i in $(seq 1 80); do
        dd if=/dev/zero of=/tmp/jfs/lru/f_$i bs=64k count=1 status=none
    done

    for i in $(seq 1 40); do
        ./juicefs warmup /tmp/jfs/lru/f_$i > /dev/null
    done

    sleep 2
    for i in $(seq 1 10); do
        cat /tmp/jfs/lru/f_$i > /dev/null
    done

    sleep 2
    for i in $(seq 41 70); do
        ./juicefs warmup /tmp/jfs/lru/f_$i > /dev/null
    done

    rm -f hot.list cold.list
    for i in $(seq 1 10); do
        echo /tmp/jfs/lru/f_$i >> hot.list
    done
    for i in $(seq 11 40); do
        echo /tmp/jfs/lru/f_$i >> cold.list
    done

    ./juicefs warmup -f hot.list --check 2>&1 | tee warmup.log
    hot_ratio=$(get_warmup_ratio)
    [[ "$hot_ratio" -eq 100 ]] || (echo "hot set ratio($hot_ratio) should be 100% for lru" && exit 1)

    ./juicefs warmup -f cold.list --check 2>&1 | tee warmup.log
    cold_ratio=$(get_warmup_ratio)
    [[ "$cold_ratio" -lt 20 ]] || (echo "cold set ratio($cold_ratio) should be less than 20% for lru" && exit 1)
}

test_inode_full(){
    prepare_test
    mount_jfsCache1 100G 1000
    ./juicefs format $META_URL myjfs
    ./juicefs mount $META_URL /tmp/jfs -d --cache-dir /var/jfsCache1 --free-space-ratio 0.2
    seq 1 1000 | xargs -P 8 -I {} sh -c 'echo {} > /tmp/jfs/test_{};'
    ./juicefs warmup /tmp/jfs/
    ./juicefs warmup /tmp/jfs/ --check 2>&1 | tee warmup.log
    sleep 3
    used_percent=$(df -i /var/jfsCache1 | tail -1  | awk '{print $5}' | tr -d %)
    [[ $used_percent -gt 85 ]] && echo "used percent($used_percent) should less than 85%" && exit 1 || true
}

test_disk_full_with_writeback(){
    prepare_test
    mount_jfsCache1 1G
    ./juicefs format $META_URL myjfs --compress zstd
    ./juicefs mount $META_URL /tmp/jfs -d --cache-dir /var/jfsCache1 --writeback --free-space-ratio 0.2 --upload-delay 5s
    dd if=/dev/urandom of=/tmp/test bs=1M count=1400
    cp /tmp/test /tmp/jfs/test
    wait_stage_uploaded
    sleep 3
    used_percent=$(df /var/jfsCache1 | tail -1  | awk '{print $5}' | tr -d %)
    [[ $used_percent -gt 80 ]] && echo "used percent($used_percent) should less than 80%" && exit 1 || true
    echo 3 > /proc/sys/vm/drop_caches
    ./juicefs warmup /tmp/jfs/test --evict
    compare_md5sum /tmp/test /tmp/jfs/test
}

test_disk_failover()
{
    prepare_test
    mount_jfsCache1
    rm -rf /var/log/juicefs.log
    rm -rf /var/jfsCache2 /var/jfsCache3
    ./juicefs format $META_URL myjfs --trash-days 0 --storage minio --bucket http://localhost:9000/test --access-key minioadmin --secret-key minioadmin
    JFS_MAX_DURATION_TO_DOWN=10s JFS_MAX_IO_DURATION=3s ./juicefs mount $META_URL /tmp/jfs -d \
        --cache-dir=/var/jfsCache1:/var/jfsCache2:/var/jfsCache3 --io-retries 1 
    dd if=/dev/urandom of=/tmp/test bs=1M count=1024
    cp /tmp/test /tmp/jfs/test
    mountpoint -q /var/jfsCache1 || { echo "/var/jfsCache1 must be mounted before stopping Redis"; exit 1; }
    /etc/init.d/redis-server stop
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup --check /tmp/jfs 2>&1 | tee warmup.log
    check_warmup_log  50
    wait_disk_down 60
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup --check /tmp/jfs 2>&1 | tee warmup.log
    check_warmup_log 98
    check_cache_distribute 1024 /var/jfsCache2 /var/jfsCache3
    echo stop minio && docker stop minio
    compare_md5sum /tmp/test /tmp/jfs/test
    docker start minio && sleep 3
}

test_disk_failover_lru()
{
    prepare_test
    mount_jfsCache1
    rm -rf /var/log/juicefs.log
    rm -rf /var/jfsCache2 /var/jfsCache3
    ./juicefs format $META_URL myjfs --trash-days 0 --storage minio --bucket http://localhost:9000/test --access-key minioadmin --secret-key minioadmin
    JFS_MAX_DURATION_TO_DOWN=10s JFS_MAX_IO_DURATION=3s ./juicefs mount $META_URL /tmp/jfs -d \
        --cache-dir=/var/jfsCache1:/var/jfsCache2:/var/jfsCache3 --io-retries 1 --cache-eviction lru
    dd if=/dev/urandom of=/tmp/test bs=1M count=1024
    cp /tmp/test /tmp/jfs/test
    mountpoint -q /var/jfsCache1 || { echo "/var/jfsCache1 must be mounted before stopping Redis"; exit 1; }
    /etc/init.d/redis-server stop
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup --check /tmp/jfs 2>&1 | tee warmup.log
    check_warmup_log  50
    wait_disk_down 60
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup --check /tmp/jfs 2>&1 | tee warmup.log
    check_warmup_log 98
    check_cache_distribute 1024 /var/jfsCache2 /var/jfsCache3
    echo stop minio && docker stop minio
    compare_md5sum /tmp/test /tmp/jfs/test
    docker start minio && sleep 3
}

test_manual_delete_cache_data_lru()
{
    prepare_test
    ./juicefs format $META_URL myjfs --trash-days 0 --storage minio --bucket http://localhost:9000/test --access-key minioadmin --secret-key minioadmin
    ./juicefs mount $META_URL /tmp/jfs -d --cache-eviction lru --cache-size 1G --cache-scan-interval -1

    dd if=/dev/urandom of=/tmp/test bs=1M count=256
    cp /tmp/test /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    check_warmup_log 95

    raw_dir=$(get_raw_dir)
    find "$raw_dir" -type f | head -n 200 | xargs rm -f
    sync
    echo 3 > /proc/sys/vm/drop_caches || true

    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    ratio=$(get_warmup_ratio)
    [[ "$ratio" -lt 90 ]] || (echo "after manually deleting cache data, warmup ratio($ratio) should be less than 90%" && exit 1)

    compare_md5sum /tmp/test /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    check_warmup_log 95
}

test_disk_failure_on_writeback()
{
    prepare_test
    mount_jfsCache1
    rm -rf /var/log/juicefs.log
    rm -rf /var/jfsCache2 /var/jfsCache3
    mkdir -p /var/jfsCache2 /var/jfsCache3
    ./juicefs format $META_URL myjfs --trash-days 0 --storage minio --bucket http://localhost:9000/test --access-key minioadmin --secret-key minioadmin
    JFS_MAX_DURATION_TO_DOWN=5s JFS_MAX_IO_DURATION=3s ./juicefs mount $META_URL /tmp/jfs -d \
        --cache-dir=/var/jfsCache? --io-retries 1 --writeback -v
    dd if=/dev/urandom of=/tmp/test bs=1M count=1024
    cp /tmp/test /tmp/jfs/test
    dd if=/dev/urandom of=/tmp/jfs/test2 bs=1M count=10
    /etc/init.d/redis-server stop
    ./juicefs warmup /tmp/jfs/test2 &
    sleep 15
    grep -q "state change from unstable to down" /var/log/juicefs.log && echo "disk should not down" && exit 1 || true
    /etc/init.d/redis-server start
    ./juicefs warmup /tmp/jfs/test
    ./juicefs warmup /tmp/jfs/test --check 2>&1 | tee warmup.log
    # TODO: the ratio should be 100%
    check_warmup_log 60
    check_cache_distribute 1024 /var/jfsCache1 /var/jfsCache2 /var/jfsCache3
    compare_md5sum /tmp/test /tmp/jfs/test
}

prepare_test()
{
    df -h /
    cleanup_test_mounts
    ./juicefs umount /tmp/jfs 2>/dev/null || umount -l /tmp/jfs 2>/dev/null || true
    umount_jfs /tmp/jfs $META_URL
    ./juicefs umount /var/jfsCache1 2>/dev/null || umount -l /var/jfsCache1 2>/dev/null || true
    python3 .github/scripts/flush_meta.py $META_URL
    if [[ "$META" == "sqlite3" ]]; then
        META_URL="sqlite3:///tmp/cache-${PPID}-$$-${RANDOM}.db"
        rm -f "${META_URL#sqlite3://}"
    fi
    rm -rf /var/jfs/myjfs || true
    rm -rf /var/jfsCache/myjfs || true
    [[ ! -f /usr/local/bin/mc ]] && .github/scripts/download_mc.sh linux-amd64 /usr/local/bin/mc && chmod +x /usr/local/bin/mc
    mc alias set myminio http://localhost:9000 minioadmin minioadmin
    mc rm --force --recursive myminio/test || true
}

wait_warmup_finish(){
    path=$1
    expected_ratio=$2
    timeout=30
    for i in $(seq 1 $timeout); do
        ./juicefs warmup $path --check 2>&1 |tee warmup.log
        ratio=$(get_warmup_ratio)
        if [[ "$ratio" == "$expected_ratio" ]]; then
            echo "warmup finished after $i seconds, ratio is $ratio, expected ratio is $expected_ratio"
            break
        else
            echo "wait warmup finish $i"
            sleep 1
        fi
        if [[ $i -eq $timeout ]]; then
            echo "wait warmup finish timeout after $timeout seconds" && exit 1
        fi
    done
}

wait_stage_uploaded()
{
    echo "wait stage upload"
    for i in {1..30}; do
        stageBlocks=$(grep "juicefs_staging_blocks" /tmp/jfs/.stats | awk '{print $2}')
        if [[ "$stageBlocks" -eq 0 ]]; then
            echo "stageBlocks is now 0"
            break
        fi
        echo "wait stage upload $i" && sleep 1
    done
    if [[ "$stageBlocks" -ne 0 ]]; then
        echo "stage blocks have not uploaded: $stageBlocks" && exit 1
    fi
}

get_staging_blocks(){
    grep "juicefs_staging_blocks" /tmp/jfs/.stats | awk '{print $2}'
}

get_staging_file_count(){
    find "$(get_rawstaging_dir)" -type f 2>/dev/null | wc -l | tr -d ' '
}

mount_jfsCache1(){
    local pid pids
    capacity=$1
    [[ -z $capacity ]] && capacity=100G
    inodes=$2
    [[ -z $inodes ]] && inodes=10000000
    /etc/init.d/redis-server start
    timeout 30s bash -c 'until nc -zv localhost 6379; do sleep 1; done'
    pids=$(ps -ww -eo pid=,comm=,args= | awk '$2 == "juicefs" && $4 == "mount" && $6 == "/var/jfsCache1" {print $1}')
    umount -l /var/jfsCache1 || true
    for pid in $pids; do
        wait_mount_process_killed "$pid" 60
    done
    rm -rf /var/jfsCache1
    redis-cli flushall
    rm -rf /var/jfs/test
    ./juicefs format "redis://localhost/1?read-timeout=3&write-timeout=1&max-retry-backoff=3" test --trash-days 0 --capacity $capacity --inodes $inodes
    ./juicefs mount redis://localhost/1 /var/jfsCache1 -d --log /tmp/juicefs.log
    # trap "echo umount /var/jfsCache1 && umount -l /var/jfsCache1" EXIT
}

get_cache_dir(){
    grep CacheDir /tmp/jfs/.config | awk -F'"' '{print $4}'
}

get_cache_eviction(){
    grep CacheEviction /tmp/jfs/.config | awk -F'"' '{print $4}'
}

get_raw_dir(){
    echo $(get_cache_dir)/raw/
}

get_rawstaging_dir(){
    echo $(get_cache_dir)/rawstaging/
}

check_evict_log(){
    ratio=$(get_warmup_ratio)
    if [[ "$ratio" -gt 0 ]]; then
        echo "cache ratio($ratio) should be 0 after evict"
        exit 1
    fi
}

check_warmup_log(){
    expected_ratio=$1
    ratio=$(get_warmup_ratio)
    if [[ "$ratio" -lt "$expected_ratio" ]]; then
        echo "cache ratio($ratio) should be more than expected_ratio($expected_ratio) after warmup"
        exit 1
    fi
}

get_cache_file_count(){
    sed -n 's/.* \([0-9]\+\) files.*/\1/p' warmup.log
}

get_cache_file_size(){
    sed -n 's/.* \([0-9]*\) MiB of.*/\1/p' warmup.log
}

get_warmup_ratio(){
    sed -n 's/.*(\([0-9]*\.[0-9]*%\)).*/\1/p' warmup.log | sed 's/%//' | awk '{print int($1)}'
}


check_cache_distribute() {
    max_total_size=$(echo "$1 * 1024" | bc | awk '{printf "%.0f", $1}')
    echo check_cache_distribute, max_total_size is $max_total_size
    shift
    total_weight=0
    declare -A weights
    declare -A sizes
    # Parse directory names and weights
    for arg in "$@"; do
        dir=$(echo "$arg" | awk -F: '{print $1}')
        weight=$(echo "$arg" | awk -F: '{print $2}')
        if [[ -z $weight ]]; then
            weight=1
        fi
        weights["$dir"]=$weight
        total_weight=$((total_weight + weight))
    done
    
    # Calculate total size and sizes of each directory
    for dir in "${!weights[@]}"; do
        echo dir is $dir
        du -sh "$dir" || true
        size=$(du -s "$dir" | awk '{print $1}')
        echo size is $size
        sizes["$dir"]=$size
    done
    
    # Check if total size exceeds max limit
    total_size=0
    for dir in "${!sizes[@]}"; do
        size=${sizes["$dir"]}
        total_size=$((total_size + size))
    done
    echo "total size is $total_size, max_total_size is $max_total_size"
    if [[ $total_size -gt $((max_total_size + max_total_size/10)) ]]; then
        echo "Total size of directories exceeds max limit"
        return 1
    fi
    
    # Check if each directory is evenly distributed based on its weight
    for dir in "${!sizes[@]}"; do
        size=${sizes["$dir"]}
        weight=${weights["$dir"]}
        avg_size=$((total_size * weight / total_weight))
        min_size=$((avg_size * 5 / 10))
        max_size=$((avg_size * 20 / 10))
        
        if [[ $size -lt $min_size || $size -gt $max_size ]]; then
            echo "$dir is not evenly distributed, size: $size, weight: $weight, ave_size: $avg_size, min_size: $min_size, max_size: $max_size"
            exit 1
        else
            echo "$dir is evenly distributed"
        fi
    done
}

wait_disk_down()
{
    timeout=$1
    for i in $(seq 1 $timeout); do
        if grep -q "state change from unstable to down" /var/log/juicefs.log; then
            echo "state changed from unstable to down after $i seconds"
            return
        else
            echo "\rWait for state change to down, $i"
            sleep 1
            count=$((count+1))
        fi
    done
    echo "Wait for state change to down timeout after $timeout seconds" && exit 1
}

test_rename_overwrite_stale_cache_with_trash(){
    prepare_test
    ./juicefs format $META_URL myjfs --trash-days 1   # trash ENABLED
    ./juicefs mount $META_URL /tmp/jfs -d --open-cache 1

    # --- case 1: same-directory overwrite with trash enabled ---
    # Write original content to dst, then overwrite via rename.
    echo "original_content" > /tmp/jfs/dst_file
    echo "new_content"      > /tmp/jfs/src_file

    # Open dst_file and keep an fd alive in a background subprocess so the inode
    # stays in the open-file table (exercises the of.InvalidateChunk path).
    exec 5</tmp/jfs/dst_file

    # Read back original content through the open fd to warm up any attr cache.
    old_data=$(cat /proc/self/fd/5)
    [[ "$old_data" != "original_content" ]] && echo "pre-rename read on fd5 should return original_content, got: $old_data" && exit 1

    # Rename src -> dst (with trash enabled, old dst goes to trash, NOT deleted).
    mv /tmp/jfs/src_file /tmp/jfs/dst_file

    # Close the fd that was keeping the old inode open.
    exec 5>&-

    # Reading dst_file through the path must now return new_content, not stale original_content.
    path_data=$(cat /tmp/jfs/dst_file)
    [[ "$path_data" != "new_content" ]] && echo "post-rename read via path should return new_content, got: $path_data" && exit 1

    # --- case 2: cross-directory overwrite with trash enabled ---
    mkdir -p /tmp/jfs/dir1 /tmp/jfs/dir2
    echo "dir1_original" > /tmp/jfs/dir1/cross_file
    echo "dir2_new"      > /tmp/jfs/dir2/cross_file

    exec 6</tmp/jfs/dir1/cross_file
    old_cross=$(cat /proc/self/fd/6)
    [[ "$old_cross" != "dir1_original" ]] && echo "pre-rename cross read should return dir1_original, got: $old_cross" && exit 1

    mv /tmp/jfs/dir2/cross_file /tmp/jfs/dir1/cross_file
    exec 6>&-

    path_cross=$(cat /tmp/jfs/dir1/cross_file)
    [[ "$path_cross" != "dir2_new" ]] && echo "post-rename cross read via path should return dir2_new, got: $path_cross" && exit 1

    # --- case 3: verify overwritten inode actually went to trash, not deleted ---
    # .trash directory should contain the overwritten inode's data after gc period.
    # Just confirm trash directory exists (trash-days=1, so items land there).
    trash_count=$(ls /tmp/jfs/.trash 2>/dev/null | wc -l)
    [[ $trash_count -eq 0 ]] && echo "trash directory should not be empty after overwrite with trash enabled" && exit 1 || true

    # --- case 4: large-file overwrite to stress chunk cache invalidation ---
    dd if=/dev/urandom of=/tmp/jfs/large_dst bs=1M count=4 2>/dev/null
    dd if=/dev/urandom of=/tmp/jfs/large_src bs=1M count=4 2>/dev/null
    src_md5=$(md5sum /tmp/jfs/large_src | awk '{print $1}')

    exec 7</tmp/jfs/large_dst
    # warm attr cache on the open fd
    stat /proc/self/fd/7 > /dev/null

    mv /tmp/jfs/large_src /tmp/jfs/large_dst
    exec 7>&-

    dst_md5=$(md5sum /tmp/jfs/large_dst | awk '{print $1}')
    [[ "$dst_md5" != "$src_md5" ]] && echo "post-rename large file md5 mismatch: expected $src_md5, got $dst_md5" && exit 1

    echo "test_rename_overwrite_stale_cache_with_trash passed"
}

source .github/scripts/common/run_test.sh && run_test $@

