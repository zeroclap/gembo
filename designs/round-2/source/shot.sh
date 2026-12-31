#!/bin/zsh
# shot.sh name "query" width height
C="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"; D=${0:a:h}
"$C" --headless=new --disable-gpu --hide-scrollbars --no-first-run --user-data-dir=$D/../.chrome --force-device-scale-factor=${5:-2} --window-size=$3,$4 --virtual-time-budget=6000 --screenshot=$D/../out/$1.png "file://$D/index.html?$2" 2>&1 | grep -iE 'error|written' | grep -v -i 'gcm\|registration' | tail -1
