/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// nolint
package meta

const scriptLookup = `
local buf = redis.call('HGET', KEYS[1], KEYS[2])
if not buf then
    error("ENOENT")
end
local ino = struct.unpack(">I8", string.sub(buf, 2))
-- double float has 52 significant bits
if ino > 4503599627370495 then
    error("ENOTSUP")
end
return {ino, redis.call('GET', "i" .. string.format("%.f", ino))}
`

const scriptResolve = `
local function unpack_attr(buf)
    local x = {}
    x.flags, x.mode, x.uid, x.gid = struct.unpack(">BHI4I4", string.sub(buf, 0, 11))
    x.type = math.floor(x.mode / 4096) % 8
    x.mode = x.mode % 4096
    x.acl = 0
    -- the access ACL id follows the 71-byte base attr (see Attr.Marshal)
    if #buf >= 79 then
        x.acl = struct.unpack(">I4", buf, 72)
    end
    return x
end

local function get_attr(ino)
    local encoded_attr = redis.call('GET', "i" .. string.format("%.f", ino))
    if not encoded_attr then
        error("ENOENT")
    end
    return unpack_attr(encoded_attr)
end

local function lookup(parent, name)
    local buf = redis.call('HGET', "d" .. string.format("%.f", parent), name)
    if not buf then
        error("ENOENT")
    end
    return struct.unpack(">BI8", buf)
end

local function has_value(tab, val)
    for index, value in ipairs(tab) do
        if value == val then
            return true
        end
    end
    return false
end

-- same as Rule.CanAccess with MODE_MASK_X
local function acl_can_exec(attr, uid, gids)
    local rule = redis.call('HGET', 'acl', tostring(attr.acl))
    if not rule then
        error("ENOTSUP")
    end
    local owner, group, mask, other, count, pos = struct.unpack(">HHHHI4", rule)
    if attr.uid == uid then
        return owner % 2 == 1
    end
    local id, perm
    local masked = mask % 2 == 1
    for i = 1, count do
        id, perm, pos = struct.unpack(">I4H", rule, pos)
        if id == uid then
            return masked and perm % 2 == 1
        end
    end
    local matched = false
    if has_value(gids, tostring(attr.gid)) then
        if masked and group % 2 == 1 then
            return true
        end
        matched = true
    end
    count, pos = struct.unpack(">I4", rule, pos)
    for i = 1, count do
        id, perm, pos = struct.unpack(">I4H", rule, pos)
        if has_value(gids, tostring(id)) then
            if masked and perm % 2 == 1 then
                return true
            end
            matched = true
        end
    end
    if matched then
        return false
    end
    return other % 2 == 1
end

local function can_access(ino, uid, gids)
    if uid == 0 then
        return true
    end

    local attr = get_attr(ino)
    -- ACL is ignored when the mask is empty (see baseMeta.Access)
    if attr.acl ~= 0 and math.floor(attr.mode / 8) % 8 ~= 0 then
        return acl_can_exec(attr, uid, gids)
    end
    local mode = 0
    if attr.uid == uid then
        mode = math.floor(attr.mode / 64) % 8
    elseif has_value(gids, tostring(attr.gid)) then
        mode = math.floor(attr.mode / 8) % 8
    else
        mode = attr.mode % 8
    end
    return mode % 2 == 1
end

local function resolve(parent, path, uid, gids)
    local _maxIno = 4503599627370495
    local _type = 2
    for name in string.gmatch(path, "[^/]+") do
        if _type == 3 or parent > _maxIno then
            error("ENOTSUP")
        elseif _type ~= 2 then
            error("ENOTDIR")
        elseif parent > 1 and not can_access(parent, uid, gids) then 
            error("EACCESS")
        end
        _type, parent = lookup(parent, name)
    end
    if parent > _maxIno then
        error("ENOTSUP")
    end
    return {parent, redis.call('GET', "i" .. string.format("%.f", parent))}
end

return resolve(tonumber(KEYS[1]), KEYS[2], tonumber(KEYS[3]), ARGV)
`

const scriptDeleteLeakedLocks = `
local deleted = {}
for i = 1, #ARGV, 2 do
    local sid = ARGV[i]
    local field = ARGV[i + 1]
    local alive = redis.call('ZSCORE', KEYS[2], sid)
    if not alive and KEYS[3] then
        alive = redis.call('ZSCORE', KEYS[3], sid)
    end
    if not alive then
        if redis.call('HDEL', KEYS[1], field) == 1 then
            table.insert(deleted, field)
        end
    end
end
return deleted
`
