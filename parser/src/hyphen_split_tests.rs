//! `try_split_numeric_hyphen` only tests the first and last hyphen. These
//! tests hold it to the answers of the version that tested every hyphen, and
//! to not doing that version's quadratic work.

use super::*;
use std::time::{Duration, Instant};

/// The original code, which tried every hyphen in turn. Kept unchanged as the
/// definition of the right answer.
fn split_trying_every_hyphen(word: &str) -> Option<[String; 3]> {
    let chars: Vec<char> = word.chars().collect();

    for i in 0..chars.len() {
        if chars[i] != '-' {
            continue;
        }
        let left: String = chars[..i].iter().collect();
        let right: String = chars[i + 1..].iter().collect();
        if left.is_empty() || right.is_empty() {
            continue;
        }
        let left_digits = is_all_digits(&left);
        let right_digits = is_all_digits(&right);
        let right_starts_letter = right
            .chars()
            .next()
            .map(|c| c.is_alphabetic())
            .unwrap_or(false);
        let left_ends_letter = left
            .chars()
            .last()
            .map(|c| c.is_alphabetic())
            .unwrap_or(false);
        if (left_digits && right_starts_letter) || (left_ends_letter && right_digits) {
            return Some([left, "-".to_string(), right]);
        }
    }

    if word.chars().filter(|c| *c == '-').count() == 1 {
        if let Some(pos) = word.find('-') {
            let (left, rest) = word.split_at(pos);
            let right = &rest[1..];
            if is_all_digits(left) && is_all_digits(right) {
                return Some([left.to_string(), "-".to_string(), right.to_string()]);
            }
        }
    }

    None
}

/// ASCII and non-ASCII letters and digits, a letter that is also a number, a
/// combining accent, an emoji and a non-hyphen dash.
const ALPHABET: [char; 10] = ['-', '5', 'a', 'ä', '٣', 'Ⅷ', '\u{301}', '😀', '–', '.'];

#[test]
fn test_hyphen_split_matches_original_on_every_short_word() {
    // Every word of up to 5 characters: covers empty sides, `--`, one-hyphen
    // words, and each way the first and last hyphen can disagree.
    let mut words = vec![String::new()];
    let mut splits = 0;
    for len in 0..=5 {
        if len > 0 {
            words = words
                .iter()
                .flat_map(|w| ALPHABET.iter().map(move |c| format!("{}{}", w, c)))
                .collect();
        }
        for word in &words {
            let got = try_split_numeric_hyphen(word);
            assert_eq!(got, split_trying_every_hyphen(word), "word {:?}", word);
            splits += got.is_some() as u32;
        }
    }
    assert!(
        splits > 500,
        "too few splitting words to prove much: {}",
        splits
    );
}

#[test]
fn test_hyphen_split_matches_original_on_long_chains() {
    // Chains of 1-40 parts. Digit parts are common enough that both ends often
    // qualify, so the order (first hyphen wins) is tested too.
    const PARTS: [&str; 9] = ["5", "2020", "a", "luvulla", "B1", "ä", "", "٣", "x5"];
    let mut seed: u32 = 1;
    let mut next = |n: usize| {
        seed = seed.wrapping_mul(1_103_515_245).wrapping_add(12_345);
        (seed >> 16) as usize % n
    };
    let mut splits = 0;
    for _ in 0..20_000 {
        let parts: Vec<&str> = (0..1 + next(40))
            .map(|_| PARTS[next(PARTS.len())])
            .collect();
        let word = parts.join("-");
        let got = try_split_numeric_hyphen(&word);
        assert_eq!(got, split_trying_every_hyphen(&word), "word {:?}", word);
        splits += got.is_some() as u32;
    }
    assert!(
        splits > 1000,
        "too few splitting words to prove much: {}",
        splits
    );
}

#[test]
fn test_hyphen_split_first_hyphen_wins_over_last() {
    // Both ends qualify: the split must stay at the first one.
    assert_eq!(
        try_split_numeric_hyphen("65-aastane-65").unwrap(),
        ["65", "-", "aastane-65"]
    );
    // Only the last one qualifies.
    assert_eq!(
        try_split_numeric_hyphen("a-b-65").unwrap(),
        ["a-b", "-", "65"]
    );
}

#[test]
fn test_long_hyphen_chain_is_not_quadratic() {
    // Signed-out visitors can send this. Trying every hyphen takes minutes in a
    // debug build; one pass takes milliseconds, so the limit has room for a
    // slow machine.
    let chain = "a-b-".repeat(25_000) + "a";
    let started = Instant::now();
    let tokens = tokenize(&chain);
    let took = started.elapsed();
    assert_eq!(tokens, vec![(chain, false)]);
    assert!(took < Duration::from_secs(5), "took {:?}", took);
}
