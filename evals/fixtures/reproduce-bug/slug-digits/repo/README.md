# slug

Turns a title into the slug of its page URL.

```sh
sh bin/slug.sh 'Hello World'   # hello-world
```

A slug is lower case and keeps the letters a-z and the digits 0-9. Every
other run of characters becomes one dash, and there is no dash at either
end.
