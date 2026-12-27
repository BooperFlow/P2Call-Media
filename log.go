package main

import (
	"log"
	"sync"
	"time"
)

// Entry — событие для человека: ключ из texts.json и подробность. Адресов людей здесь не бывает.
type Entry struct {
	At   time.Time `json:"at"`
	Key  string    `json:"key"`
	More string    `json:"more,omitempty"`
}

type Log struct {
	mu   sync.Mutex
	last []Entry
}

func (l *Log) add(key, more string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last = append(l.last, Entry{time.Now(), key, more})
	if len(l.last) > 100 {
		l.last = l.last[len(l.last)-100:]
	}
	log.Println(say("ru", key), more)
}

func (l *Log) list() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry{}, l.last...)
}
