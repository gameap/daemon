echo "Server starting..."

Start-Sleep -Seconds 0.3

echo "Loading configuration..."

Start-Sleep -Seconds 2

echo "Server started"

# Still running when the test cancels the start, as run2.sh is.
Start-Sleep -Seconds 30