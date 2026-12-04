#ifndef SC_SQL_MATCH_H
#define SC_SQL_MATCH_H

#include <stddef.h>
#include <string.h>

static inline int sc_sql_is_ws(unsigned char c) {
    return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v';
}

static inline unsigned char sc_sql_ascii_lower(unsigned char c) {
    return (c >= 'A' && c <= 'Z') ? (unsigned char)(c + ('a' - 'A')) : c;
}

static inline const char *sc_sql_skip_ws_and_comments_n(const char *sql, int n, int *rem_out) {
    if (!sql) {
        if (rem_out) *rem_out = 0;
        return NULL;
    }
    const char *p = sql;
    const char *end = n >= 0 ? sql + n : NULL;
    while (end ? (p < end && *p) : *p) {
        if (sc_sql_is_ws((unsigned char)*p)) {
            p++;
            continue;
        }
        if (*p == '-' && (end ? (p + 1 < end && p[1] == '-') : (p[1] == '-'))) {
            p += 2;
            while ((end ? (p < end && *p) : *p) && *p != '\n') p++;
            if ((end ? (p < end && *p == '\n') : (*p == '\n'))) p++;
            continue;
        }
        if (*p == '/' && (end ? (p + 1 < end && p[1] == '*') : (p[1] == '*'))) {
            p += 2;
            int closed = 0;
            while (end ? (p + 1 < end && *p && p[1]) : (*p && p[1])) {
                if (p[0] == '*' && p[1] == '/') {
                    p += 2;
                    closed = 1;
                    break;
                }
                p++;
            }
            if (!closed) {
                /* Unterminated block comment: fail closed without overreading. */
                if (rem_out) *rem_out = 0;
                if (end) return end;
                while (*p) p++;
                return p;
            }
            continue;
        }
        break;
    }
    if (rem_out) *rem_out = end ? (int)(end - p) : -1;
    return p;
}

static inline const char *sc_sql_skip_ws_and_comments(const char *sql) {
    return sc_sql_skip_ws_and_comments_n(sql, -1, NULL);
}

static inline int sc_sql_istarts_with_n(const char *sql, int n, const char *prefix, size_t plen) {
    if (!sql || !prefix) return 0;
    if (n >= 0 && (size_t)n < plen) return 0;
    for (size_t i = 0; i < plen; i++) {
        unsigned char a = (unsigned char)sql[i];
        unsigned char b = (unsigned char)prefix[i];
        if (!a || sc_sql_ascii_lower(a) != sc_sql_ascii_lower(b)) return 0;
    }
    return 1;
}

static inline int sc_sql_istarts_with(const char *sql, const char *prefix) {
    return (sql && prefix) ? sc_sql_istarts_with_n(sql, -1, prefix, strlen(prefix)) : 0;
}

static inline const char *sc_sql_istrstr(const char *hay, const char *needle) {
    if (!hay || !needle) return NULL;
    size_t nlen = strlen(needle);
    if (!nlen) return hay;
    unsigned char first = sc_sql_ascii_lower((unsigned char)needle[0]);
    for (const char *p = hay; *p; p++) {
        if (sc_sql_ascii_lower((unsigned char)*p) == first && sc_sql_istarts_with_n(p, -1, needle, nlen))
            return p;
    }
    return NULL;
}

static inline int sc_sql_only_trailing_ws_semi_comments_n(const char *p, const char *end) {
    if (!p) return 0;
    while (end ? (p < end && *p) : *p) {
        if (sc_sql_is_ws((unsigned char)*p) || *p == ';') {
            p++;
            continue;
        }
        if (*p == '-' && (end ? (p + 1 < end && p[1] == '-') : (p[1] == '-'))) {
            p += 2;
            while ((end ? (p < end && *p) : *p) && *p != '\n') p++;
            if ((end ? (p < end && *p == '\n') : (*p == '\n'))) p++;
            continue;
        }
        if (*p == '/' && (end ? (p + 1 < end && p[1] == '*') : (p[1] == '*'))) {
            p += 2;
            int closed = 0;
            while (end ? (p + 1 < end && *p && p[1]) : (*p && p[1])) {
                if (p[0] == '*' && p[1] == '/') {
                    p += 2;
                    closed = 1;
                    break;
                }
                p++;
            }
            if (!closed) return 0;
            continue;
        }
        return 0;
    }
    return 1;
}

static inline int sc_sql_only_trailing_ws_semi_comments(const char *p) {
    return sc_sql_only_trailing_ws_semi_comments_n(p, NULL);
}

#endif
