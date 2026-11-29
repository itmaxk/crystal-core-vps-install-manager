#!/bin/bash
# Crystal-Core VPS Install Manager: раскладка, которую не сбрасывает RDP.
#
# xorgxrdp при каждом подключении и переподключении RDP-клиента применяет
# раскладку, присланную клиентом (rdpLoadLayout), и затирает остальные группы
# и опцию переключения. Сторож замечает это и возвращает раскладку из
# /etc/default/keyboard.
#
# Запускается автозапуском XFCE; установщик также запускает его в уже открытых
# (в том числе отключённых) сессиях.
#
#   vps-setup-xkb-layout          — следить за раскладкой
#   vps-setup-xkb-layout --once   — применить один раз и выйти
set -u

INTERVAL=${VPS_SETUP_XKB_INTERVAL:-2}
MAX_FAILURES=5

LAYOUT=us,ru
MODEL=pc105
VARIANT=
OPTIONS=grp:alt_shift_toggle
unset XKBLAYOUT XKBMODEL XKBVARIANT XKBOPTIONS
if [ -r /etc/default/keyboard ]; then
	# shellcheck disable=SC1091
	. /etc/default/keyboard
	LAYOUT=${XKBLAYOUT-$LAYOUT}
	MODEL=${XKBMODEL-$MODEL}
	VARIANT=${XKBVARIANT-$VARIANT}
	OPTIONS=${XKBOPTIONS-$OPTIONS}
fi

command -v setxkbmap >/dev/null 2>&1 || exit 0

apply() {
	setxkbmap -model "$MODEL" -layout "$LAYOUT" -variant "$VARIANT" -option "$OPTIONS"
}

[ -n "${DISPLAY:-}" ] || exit 0

if [ "${1:-}" = "--once" ]; then
	apply
	exit
fi

failures=0
while :; do
	query=$(setxkbmap -query 2>/dev/null) || query=""
	if [ -z "$query" ]; then
		failures=$((failures + 1))
		# Сессия закрылась — не оставляем висящий процесс.
		if [ "$failures" -ge "$MAX_FAILURES" ]; then
			exit 0
		fi
		sleep "$INTERVAL"
		continue
	fi
	layout_now=$(printf '%s\n' "$query" | sed -n 's/^layout:[[:space:]]*//p')
	options_now=$(printf '%s\n' "$query" | sed -n 's/^options:[[:space:]]*//p')
	if [ "$layout_now" != "$LAYOUT" ] || [ "$options_now" != "$OPTIONS" ]; then
		if apply; then
			failures=0
		else
			failures=$((failures + 1))
			if [ "$failures" -ge "$MAX_FAILURES" ]; then
				exit 0
			fi
		fi
	fi
	sleep "$INTERVAL"
done
