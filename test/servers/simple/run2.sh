#!/usr/bin/env bash

trap ctrl_c INT

function ctrl_c() {
  echo "Stopping server..."
  exit 0
}

echo "Server starting..."
sleep 0.3
echo "Loading configuration..."

sleep 2
echo "Server started"

# The sleep takes the place of the shell: killing the start leaves no process
# behind that holds its output.
exec sleep 30
