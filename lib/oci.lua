local cmd = require("cmd")
local file = require("file")
local json = require("json")
local contract = require("contract")
local versions = require("versions")
local M = {}

local function run(command, env)
    env = env or {}
    env.LC_ALL = "C"
    return cmd.exec(command, { env = env, timeout = 120 })
end

-- Registry reads retry transport errors only. Failed digest, size and
-- attestation checks are raised outside this function and fail at once.
local function oras(command, env)
    local started = os.time()
    for attempt = 1, 3 do
        local ok, result = pcall(run, "oras " .. command, env)
        if ok then
            return result
        end
        local message = tostring(result):lower()
        local transport = message:find("connection refused", 1, true)
            or message:find("connection reset", 1, true)
            or message:find("timeout", 1, true)
            or message:find("timed out", 1, true)
            or message:find("deadline exceeded", 1, true)
            or message:find("status code 5%d%d")
        if attempt == 3 or not transport or os.time() - started > 180 then
            error(result, 0)
        end
        run("sleep 3")
    end
end

local function hash(path)
    local command = RUNTIME.osType == "darwin" and 'shasum -a 256 "$FILE"' or 'sha256sum "$FILE"'
    local result = run(command, { FILE = path }):match("^(%x+)")
    assert(result and #result == 64, "could not hash downloaded content")
    return "sha256:" .. result:lower()
end

local function check_file(path, descriptor)
    local stat = file.stat(path)
    assert(stat and stat.is_file and not stat.is_symlink and stat.size == descriptor.size, "download size mismatch")
    assert(hash(path) == contract.digest(descriptor.digest), "download digest mismatch")
end

-- Cache only immutable archive bytes. Copy before checking so another writer
-- cannot change the bytes between verification and extraction.
local function archive_blob(repository, descriptor, destination)
    local root = run('printf "%s" "${MISE_CACHE_DIR-}"')
    local cached
    if root and root ~= "" then
        cached = file.join_path(root, "mise-oci", "archives", "sha256", descriptor.digest:sub(8))
        local ok = pcall(function()
            run('test -f "$CACHE" && test ! -L "$CACHE" && cp "$CACHE" "$FILE"', {
                CACHE = cached,
                FILE = destination,
            })
            check_file(destination, descriptor)
        end)
        if ok then
            return
        end
    end
    oras('blob fetch --plain-http=false --output "$FILE" "$REF"', {
        FILE = destination,
        REF = repository .. "@" .. descriptor.digest,
    })
    check_file(destination, descriptor)
    if cached then
        -- A private temporary directory and same-filesystem rename prevent
        -- readers from observing a partial publication. Concurrent downloads
        -- may duplicate work, but all published bytes have been verified.
        pcall(function()
            run(
                'test -d "$ROOT" && mkdir -p "$DIR" && '
                    .. 'STAGE=$(mktemp -d "$DIR/.partial.XXXXXXXX") && '
                    .. "trap 'rm -rf \"$STAGE\"' EXIT HUP INT TERM; "
                    .. 'test -n "$STAGE" && cp "$FILE" "$STAGE/blob" && mv -f "$STAGE/blob" "$CACHE"',
                {
                    ROOT = root,
                    DIR = file.join_path(root, "mise-oci", "archives", "sha256"),
                    FILE = destination,
                    CACHE = cached,
                }
            )
        end)
    end
end

local function manifest(repository, digest, path, descriptor)
    oras(
        'manifest fetch --plain-http=false --output "$FILE" "$REF"',
        { FILE = path, REF = repository .. "@" .. digest }
    )
    if descriptor then
        check_file(path, descriptor)
    else
        local stat = file.stat(path)
        assert(stat and stat.is_file and stat.size <= 1024 * 1024, "oversized OCI index")
        assert(hash(path) == digest, "index digest mismatch")
    end
    return json.decode(file.read(path))
end

local bundle_type = "application/vnd.dev.sigstore.bundle.v0.3+json"
local provenance = "https://slsa.dev/provenance/v1"

local function verify(options, digest, path, index_path)
    local discovery = json.decode(
        oras(
            'discover --plain-http=false --depth 1 --format json --artifact-type "$TYPE" "$REF"',
            { TYPE = bundle_type, REF = options.repository .. "@" .. digest }
        )
    )
    assert(discovery.digest == digest and type(discovery.referrers) == "table", "wrong referrer subject")
    for _, entry in ipairs(discovery.referrers) do
        -- Annotations can only narrow the search. gh authenticates the predicate and index bytes.
        local hint = (entry.annotations or {})["dev.sigstore.bundle.predicateType"]
        if not hint or hint == provenance then
            contract.descriptor(entry, contract.manifest_type, 1024 * 1024)
            local referrer = manifest(options.repository, entry.digest, file.join_path(path, "referrer.json"), entry)
            assert(
                referrer.artifactType == bundle_type and referrer.subject.digest == digest and #referrer.layers == 1,
                "invalid bundle manifest"
            )
            local layer = contract.descriptor(referrer.layers[1], bundle_type, 16 * 1024 * 1024)
            local bundle = file.join_path(path, "bundle.json")
            oras(
                'blob fetch --plain-http=false --output "$FILE" "$REF"',
                { FILE = bundle, REF = options.repository .. "@" .. layer.digest }
            )
            check_file(bundle, layer)
            -- Reproducible releases can have several signers. Require a full match on one bundle.
            local ok = pcall(
                run,
                'gh attestation verify "$INDEX" --bundle "$BUNDLE" --repo "$SOURCE" --cert-identity "$SUBJECT" --cert-oidc-issuer "$ISSUER" --deny-self-hosted-runners --predicate-type "$PREDICATE" --format json > /dev/null',
                {
                    INDEX = index_path,
                    BUNDLE = bundle,
                    SOURCE = options.source,
                    SUBJECT = options.subject,
                    ISSUER = options.issuer,
                    PREDICATE = provenance,
                    XDG_CACHE_HOME = file.join_path(path, "gh-cache"),
                }
            )
            if ok then
                return
            end
        end
    end
    error("no verified SLSA provenance for this index, source and workflow")
end

function M.list_versions(ctx)
    local options = contract.options(ctx.options, ctx.tool)
    local tags = oras('repo tags --plain-http=false "$REPOSITORY"', { REPOSITORY = options.repository })
    return versions.from_tags(tags, options.prefix)
end

function M.install(ctx)
    local options = contract.options(ctx.options, ctx.tool)
    local os_name, arch = contract.platform(RUNTIME)
    assert(versions.parse(ctx.version), "version must be SemVer without build metadata")
    local tag = options.prefix .. ctx.version
    assert(#tag <= 128, "OCI tag exceeds 128 characters")
    run('mkdir -p "$DIR"', { DIR = ctx.download_path })

    local resolved = oras('resolve --plain-http=false "$REF"', { REF = options.repository .. ":" .. tag }):match(
        "^%s*(sha256:%x+)%s*$"
    )
    local digest = contract.digest(resolved)
    assert(not options.digest or digest == options.digest, "configured index digest does not match resolved tag")
    local index_path = file.join_path(ctx.download_path, "index.json")
    local index = manifest(options.repository, digest, index_path)
    if options.verification == "attestation" then
        verify(options, digest, ctx.download_path, index_path)
    end
    local selected = contract.select(index, os_name, arch)
    local child =
        manifest(options.repository, selected.digest, file.join_path(ctx.download_path, "manifest.json"), selected)
    local layer = contract.archive(child)
    local archive = file.join_path(ctx.download_path, "tool.tar.gz")
    archive_blob(options.repository, layer, archive)

    local listing = run('tar -tzf "$ARCHIVE"', { ARCHIVE = archive })
    local verbose = run('tar -tvzf "$ARCHIVE"', { ARCHIVE = archive })
    local member = contract.archive_member(listing, verbose, options.binary)
    local staged = file.join_path(ctx.download_path, "binary")
    -- Stream one regular member to a fixed file; never let tar choose filesystem paths.
    run(
        'ulimit -f 524288 && tar -xOzf "$ARCHIVE" "$MEMBER" > "$FILE"',
        { ARCHIVE = archive, MEMBER = member, FILE = staged }
    )
    local stat = file.stat(staged)
    assert(
        stat and stat.is_file and not stat.is_symlink and stat.size > 0 and stat.size <= 256 * 1024 * 1024,
        "invalid or oversized executable"
    )
    run('chmod 755 "$FILE"', { FILE = staged })
    local destination = file.join_path(ctx.install_path, "bin", options.binary)
    -- Stage on the installation filesystem, then publish by rename.
    run('mkdir -p "$DIR" && cp "$SOURCE" "$STAGED" && chmod 755 "$STAGED"', {
        DIR = file.join_path(ctx.install_path, "bin"),
        SOURCE = staged,
        STAGED = destination .. ".partial",
    })
    file.move(destination .. ".partial", destination)
    print("Verified OCI index " .. digest .. " (" .. os_name .. "/" .. arch .. ", " .. options.verification .. ")")
end

return M
