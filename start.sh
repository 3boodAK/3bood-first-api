#!/bin/sh
echo "Starting Redis Server locally..."
redis-server --protected-mode no &

echo "Starting Go Application..."
./main