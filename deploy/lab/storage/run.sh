#!/usr/bin/env bash
set -euo pipefail
umask 077

die() { printf '%s\n' "$*" >&2; exit 1; }

[[ $# == 1 && $1 == /* && -d $1 ]] || die 'Uso: run.sh /caminho/absoluto/privado/existente'
out=$(realpath -e -- "$1")
lab=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
repo=$(realpath -e -- "$lab/../../..")
[[ $out != "$repo" && $out != "$repo/"* ]] || die 'O destino deve ficar fora do checkout.'
mode=$(stat -c '%a' -- "$out")
[[ -O $out && -w $out && -x $out && $((8#$mode & 077)) == 0 ]] || die 'Use um diretório privado do seu usuário (chmod 700).'
exec 9<"$out"
flock -n 9 || die 'Já existe uma execução neste diretório.'

report_failure() {
    local report_tmp
    report_tmp=$(mktemp -- "$out/.result.XXXXXXXX")
    printf '{"status":"failed","stage":"%s"}\n' "$stage" > "$report_tmp"
    mv -fT -- "$report_tmp" "$out/result.json"
}

scratch=''
stage=preflight
lab_pid=''
cleanup() {
    local status=$? runner_report=0 removed=1
    trap - EXIT
    if [[ -n $scratch ]]; then
        [[ ! -f $scratch/reported ]] || runner_report=1
        if [[ -s $scratch/minio.cid ]]; then
            # Retry cleanup even if the interpreter was killed mid-run.
            timeout 45 podman --root "$scratch/podman-root" --runroot "$scratch/podman-run" \
                --tmpdir "$scratch/podman-tmp" --storage-driver vfs rm --force --ignore \
                --cidfile "$scratch/minio.cid" || removed=0
        fi
        # Layers can contain files owned by subordinate UIDs.
        if (( removed == 0 )) || { ! find "$scratch" -xdev -depth -delete 2>/dev/null &&
            ! podman unshare find "$scratch" -xdev -depth -delete; }; then
            printf 'Falha ao limpar %s\n' "$scratch" >&2
            stage=cleanup
            runner_report=0
            status=1
        fi
    fi
    if (( status != 0 && runner_report == 0 )); then
        report_failure
    fi
    exit "$status"
}
interrupt() {
    if [[ -n $lab_pid ]]; then
        kill -TERM "$lab_pid" 2>/dev/null || true
        wait "$lab_pid" || true
    fi
    exit 130
}
trap cleanup EXIT
trap interrupt INT TERM

profile=${LAB_GB:-1}
case $profile in
    1|10|50|100|250) ;;
    *) die 'LAB_GB deve ser 1, 10, 50, 100 ou 250.' ;;
esac
[[ $(id -u) != 0 ]] || die 'Execute o laboratório como usuário rootless.'
for cmd in uv podman; do
    command -v "$cmd" >/dev/null || die "Instale $cmd antes de executar o laboratório."
done

cache=$(realpath -e -- "${HOME}/.cache" 2>/dev/null || realpath -e -- "$HOME")
[[ $cache != "$repo" && $cache != "$repo/"* ]] || die 'O diretório temporário deve ficar fora do checkout.'
scratch=$(mktemp -d -- "$cache/curral-storage.XXXXXXXX")
[[ $out != "$scratch/"* ]] || die 'O destino deve sobreviver à limpeza do laboratório.'

stage=disk_check
if [[ $(stat -c '%d' -- "$scratch") == "$(stat -c '%d' -- "$out")" ]]; then
    df -B1 --output=avail -- "$out" | awk -v min="$(((3 * profile + 3) * 1000000000))" 'NR == 2 {exit ($1 < min)}' ||
        die "Espaço insuficiente para LAB_GB=$profile. Reserve $((3 * profile + 3)) GB no sistema de arquivos compartilhado."
else
    df -B1 --output=avail -- "$scratch" | awk -v min="$(((2 * profile + 2) * 1000000000))" 'NR == 2 {exit ($1 < min)}' ||
        die "Espaço insuficiente em $cache. Reserve $((2 * profile + 2)) GB."
    output_gb=$(((3 * profile + 1) / 2 + 1))
    df -B1 --output=avail -- "$out" | awk -v min="$((output_gb * 1000000000))" 'NR == 2 {exit ($1 < min)}' ||
        die "Espaço insuficiente em $out. Reserve $output_gb GB."
fi

stage=dependencies
cd -- "$scratch"
export TMPDIR="$scratch/tmp" UV_CACHE_DIR="$scratch/uv-cache" UV_PROJECT_ENVIRONMENT="$scratch/venv"
mkdir -- "$TMPDIR"
uv sync --project "$lab" --locked --no-install-project --python 3.12 --no-python-downloads

stage=runner
"$UV_PROJECT_ENVIRONMENT/bin/python" -B "$lab/lab.py" "$out" "$scratch" "$profile" &
lab_pid=$!
status=0
wait "$lab_pid" || status=$?
lab_pid=''
exit "$status"
